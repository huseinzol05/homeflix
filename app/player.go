package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/huseinzol05/homeflix/cast"
	"github.com/huseinzol05/homeflix/media"
)

// session is one movie on the TV.
type session struct {
	movie *media.Movie
	token string
	file  string  // the file to send as it is, or "" to convert
	base  float64 // where the stream starts in the movie
	sub   int     // subtitle index, -1 for none
	sync  int     // milliseconds the sound is moved
	width int     // widest picture to send
	rate  float64
	pos   float64
	tries int // restarts since it last played well
	good  int // seconds played since the last start
}

// turnTo makes x a session for another episode, with the same kind of subtitles.
func (x *session) turnTo(m *media.Movie) {
	label := ""
	if x.sub >= 0 {
		label = x.movie.Subs[x.sub].Label
	}
	x.movie, x.pos, x.sub, x.tries = m, 0, -1, 0
	for i, s := range m.Subs {
		if label != "" && s.Label == label {
			x.sub = i
			break
		}
	}
}

// player keeps one movie going on one TV.
type player struct {
	app *App

	op sync.Mutex // one command at a time

	mu     sync.Mutex
	client *cast.Client
	sess   *session
	busy   string
	err    string
	note   string
	server net.Listener
}

// PlayerState is what the page shows.
type PlayerState struct {
	Movie    string  `json:"movie"`
	State    string  `json:"state"`
	Busy     string  `json:"busy"`
	Error    string  `json:"error"`
	Note     string  `json:"note"`
	Time     float64 `json:"time"`
	Duration float64 `json:"duration"`
	Volume   float64 `json:"volume"`
	Sub      int     `json:"sub"`
	Sync     int     `json:"sync"`
	Rate     float64 `json:"rate"`
	Direct   bool    `json:"direct"`
	Online   bool    `json:"online"`
	TVApp    string  `json:"tvApp"`
}

func (p *player) state() PlayerState {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := PlayerState{State: "IDLE", Busy: p.busy, Error: p.err, Note: p.note, Sub: -1, Rate: 1}
	if p.client != nil {
		c := p.client.Status()
		s.Online, s.Volume, s.TVApp = true, c.Volume, c.App
		if p.sess != nil {
			s.State = c.State
		}
	}
	if x := p.sess; x != nil {
		s.Movie, s.Time, s.Duration = x.movie.ID, x.pos, x.movie.Duration
		s.Sub, s.Sync, s.Rate, s.Direct = x.sub, x.sync, x.rate, x.file != ""
	}
	return s
}

func (p *player) connect(ctx context.Context) (*cast.Client, error) {
	p.mu.Lock()
	c := p.client
	p.mu.Unlock()
	if c != nil {
		select {
		case <-c.Done():
		default:
			return c, nil
		}
	}
	addr := p.app.tv()
	if addr == "" {
		return nil, errors.New("choose a TV first")
	}
	c, err := cast.Dial(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("the TV does not answer; is it on? (%w)", err)
	}
	p.mu.Lock()
	p.client = c
	p.mu.Unlock()
	return c, nil
}

func (p *player) disconnect() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client != nil {
		p.client.Close()
	}
	p.client, p.sess = nil, nil
}

func (p *player) setBusy(s string) { p.mu.Lock(); p.busy = s; p.mu.Unlock() }

// do runs one command and keeps its error for the page.
func (p *player) do(busy string, f func(context.Context) error) error {
	p.op.Lock()
	defer p.op.Unlock()
	return p.locked(busy, f)
}

// locked is do for callers that hold p.op.
func (p *player) locked(busy string, f func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	defer cancel()
	p.setBusy(busy)
	err := f(ctx)
	p.mu.Lock()
	p.busy, p.err = "", ""
	if err != nil {
		p.err = err.Error()
	}
	p.mu.Unlock()
	return err
}

func (p *player) play(m *media.Movie, start float64, sub int) error {
	return p.do("Starting on the TV", func(ctx context.Context) error {
		if sub >= len(m.Subs) {
			sub = -1
		}
		if start > m.Duration-5 {
			start = 0
		}
		return p.load(ctx, &session{movie: m, pos: start, sub: sub, rate: 1, sync: p.app.sync()})
	})
}

// load starts x on the TV at x.pos.
func (p *player) load(ctx context.Context, x *session) error {
	c, err := p.connect(ctx)
	if err != nil {
		return err
	}
	host, err := p.listen(p.app.tv())
	if err != nil {
		return err
	}
	b := make([]byte, 12)
	rand.Read(b)
	x.pos, x.width = x.movie.OnFrame(x.pos), p.app.width()
	x.token, x.base, x.file, x.good = hex.EncodeToString(b), x.pos, "", 0
	start := 0.0
	if x.sync == 0 {
		if prepared := media.PreparedPath(x.movie, p.app.preparedDir(), x.width); exists(prepared) {
			x.file = prepared
		} else if x.movie.Direct && x.movie.Width <= x.width {
			x.file = x.movie.Path
		}
	}
	note := ""
	if x.sub >= 0 && !media.QuickVTT(x.movie, x.movie.Subs[x.sub], p.app.cacheDir()) {
		x.sub = -1
		note = "Getting the subtitles from Google Drive. This takes a few minutes; the movie starts without them."
		p.app.fetchSubs(x.movie)
	}
	p.mu.Lock()
	p.note = note
	p.mu.Unlock()
	if x.file != "" {
		x.base, start = 0, x.pos
	}
	m := cast.Media{URL: fmt.Sprintf("http://%s/%s/movie.mp4", host, x.token), ContentType: "video/mp4", Title: x.movie.Title, Start: start}
	if x.sub >= 0 {
		// Read them first: the TV gives up on subtitles that take long.
		p.setBusy("Reading the subtitles")
		if _, err := media.VTT(ctx, x.movie, x.movie.Subs[x.sub], p.app.cacheDir()); err != nil {
			return err
		}
		p.setBusy("Starting on the TV")
		s := x.movie.Subs[x.sub]
		m.Subtitles = []cast.Subtitle{{URL: fmt.Sprintf("http://%s/%s/%d.vtt", host, x.token, x.sub), Name: s.Label, Language: s.Language}}
	}
	p.mu.Lock()
	p.sess = nil // the watcher must not take the old player's end for this movie's
	p.mu.Unlock()
	// A player that is running takes the new stream at once. One that failed
	// before refuses every later load, so then a new one is started.
	asked, warm := time.Now(), c.Status().State != "IDLE"
	if !warm {
		if err := c.Stop(ctx); err != nil {
			return err
		}
	}
	p.mu.Lock()
	p.sess = x
	p.mu.Unlock()
	if warm {
		quick, cancel := context.WithTimeout(ctx, 12*time.Second)
		err = c.Load(quick, m)
		cancel()
		if err != nil {
			log.Printf("the open player refused (%v), starting a new one", err)
			err = c.Stop(ctx)
		}
		warm = err == nil && c.Status().URL == m.URL
	}
	if err == nil && !warm {
		err = c.Load(ctx, m)
	}
	if err != nil {
		p.mu.Lock()
		p.sess = nil
		p.mu.Unlock()
		return err
	}
	if x.rate != 1 {
		c.Rate(ctx, x.rate)
	}
	log.Printf("playing %q from %.0fs after %.1fs (converted: %t)", x.movie.Title, x.pos, time.Since(asked).Seconds(), x.file == "")
	return nil
}

// change edits the running session; when it needs a new stream, it reloads.
func (p *player) change(busy string, f func(ctx context.Context, c *cast.Client, x *session) (reload bool, err error)) error {
	return p.do(busy, func(ctx context.Context) error {
		p.mu.Lock()
		x, c := p.sess, p.client
		if x == nil || c == nil {
			p.mu.Unlock()
			return errors.New("nothing is playing")
		}
		next := *x
		p.mu.Unlock()
		reload, err := f(ctx, c, &next)
		if err != nil {
			return err
		}
		if reload {
			return p.load(ctx, &next)
		}
		p.mu.Lock()
		if p.sess == x {
			x.rate, x.pos = next.rate, next.pos
		}
		p.mu.Unlock()
		return nil
	})
}

func (p *player) seek(t float64) error {
	return p.change("Moving", func(ctx context.Context, c *cast.Client, x *session) (bool, error) {
		x.pos = min(max(t, 0), max(x.movie.Duration-2, 0))
		if x.file == "" {
			return true, nil
		}
		return false, c.Seek(ctx, x.pos)
	})
}

func (p *player) stop() error {
	return p.do("Stopping", func(ctx context.Context) error {
		p.save()
		p.mu.Lock()
		c := p.client
		p.sess = nil
		p.mu.Unlock()
		if c == nil {
			return nil
		}
		return c.Stop(ctx)
	})
}

func (p *player) save() {
	p.mu.Lock()
	x := p.sess
	if x == nil {
		p.mu.Unlock()
		return
	}
	id, pos, total := x.movie.ID, x.pos, x.movie.Duration
	p.mu.Unlock()
	seen := pos > total*0.96
	if seen {
		pos = 0
	}
	p.app.setProgress(id, pos, seen)
}

// watch follows the TV: it keeps the position, restarts a broken stream and
// keeps the Mac awake during a movie.
func (p *player) watch() {
	var awake *exec.Cmd
	for i := 0; ; i++ {
		time.Sleep(time.Second)
		p.mu.Lock()
		c, x := p.client, p.sess
		p.mu.Unlock()
		if on := x != nil; on != (awake != nil) {
			if on {
				awake = exec.Command("caffeinate", "-i", "-w", strconv.Itoa(os.Getpid()))
				if awake.Start() != nil {
					awake = nil
				}
			} else {
				awake.Process.Kill()
				awake.Wait()
				awake = nil
			}
		}
		if x == nil || c == nil || !p.op.TryLock() {
			continue
		}
		p.follow(c, x, i%10 == 0)
		p.op.Unlock()
	}
}

// follow does one second of watching. The caller holds p.op, so no command can
// change the session between reading the TV's state and acting on it.
func (p *player) follow(c *cast.Client, x *session, refresh bool) {
	lost := false
	select {
	case <-c.Done():
		lost = true
	default:
		if refresh {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			c.Refresh(ctx)
			cancel()
		}
	}
	s := c.Status()
	p.mu.Lock()
	if p.sess != x {
		p.mu.Unlock()
		return
	}
	if !lost && s.State != "IDLE" && s.Time > 0 {
		x.pos = min(x.base+s.Time, x.movie.Duration)
		if s.State == "PLAYING" {
			if x.good++; x.good > 60 {
				x.tries = 0
			}
		}
	}
	pos, tries := x.pos, x.tries
	p.mu.Unlock()
	if refresh {
		p.save()
	}
	if !lost && s.State != "IDLE" {
		return
	}
	// The remote's stop button gives CANCELLED, or no reason when it closes the player.
	broken := lost || s.IdleReason == "ERROR" || s.IdleReason == "FINISHED" && pos < x.movie.Duration-30
	if !broken || tries >= 3 {
		if p.save(); !broken && s.IdleReason == "FINISHED" {
			p.app.setProgress(x.movie.ID, 0, true)
		}
		p.mu.Lock()
		p.sess = nil
		p.mu.Unlock()
		if n := p.app.next(x.movie); n != nil && !broken && s.IdleReason == "FINISHED" && p.app.goesOn() {
			next := *x
			next.turnTo(n)
			p.locked("Starting the next episode", func(ctx context.Context) error { return p.load(ctx, &next) })
		}
		return
	}
	log.Printf("the stream broke at %.0fs (%s), starting it again", pos, s.IdleReason)
	for broken = true; broken && tries < 3; {
		tries++
		next := *x
		next.tries = tries
		broken = p.locked("Reconnecting", func(ctx context.Context) error { return p.load(ctx, &next) }) != nil
		if broken {
			time.Sleep(2 * time.Second)
		}
	}
}

// choose switches to another TV.
func (p *player) choose(d cast.Device) error {
	return p.do("", func(context.Context) error {
		p.mu.Lock()
		playing := p.sess != nil
		p.mu.Unlock()
		if playing {
			return errors.New("stop the movie first")
		}
		p.disconnect()
		p.app.update(func(s *settings) { s.TV = d })
		return nil
	})
}

// listen opens the port the TV fetches from, on the network the TV is on.
func (p *player) listen(tv string) (string, error) {
	u, err := net.Dial("udp", tv)
	if err != nil {
		return "", err
	}
	ip := u.LocalAddr().(*net.UDPAddr).IP
	u.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.server != nil {
		if p.server.Addr().(*net.TCPAddr).IP.Equal(ip) {
			return p.server.Addr().String(), nil
		}
		p.server.Close()
	}
	p.server, err = net.Listen("tcp", net.JoinHostPort(ip.String(), "0"))
	if err != nil {
		return "", err
	}
	go (&http.Server{Handler: http.HandlerFunc(p.serveTV), ReadHeaderTimeout: 10 * time.Second}).Serve(p.server)
	return p.server.Addr().String(), nil
}

// serveTV answers only for the movie that is playing, under a random address.
func (p *player) serveTV(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	x := p.sess
	p.mu.Unlock()
	token, name, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if x == nil || token != x.token || r.Method != "GET" && r.Method != "HEAD" && r.Method != "OPTIONS" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Headers", "*")
	if r.Method == "OPTIONS" {
		return
	}
	if n, ok := strings.CutSuffix(name, ".vtt"); ok {
		i, err := strconv.Atoi(n)
		if err != nil || i < 0 || i >= len(x.movie.Subs) {
			http.NotFound(w, r)
			return
		}
		b, err := media.VTT(r.Context(), x.movie, x.movie.Subs[i], p.app.cacheDir())
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		log.Printf("the TV fetched the %s subtitles", x.movie.Subs[i].Label)
		w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
		w.Write(media.Shift(b, x.base))
		return
	}
	if name != "movie.mp4" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "video/mp4")
	if x.file != "" {
		f, err := os.Open(x.file)
		if err != nil {
			http.Error(w, "the movie file is gone", 404)
			return
		}
		defer f.Close()
		http.ServeContent(w, r, "", time.Time{}, f)
		return
	}
	if rg := r.Header.Get("Range"); rg != "" && rg != "bytes=0-" {
		// A converted stream cannot be joined halfway; the watcher restarts it.
		http.Error(w, "no ranges", http.StatusRequestedRangeNotSatisfiable)
		return
	}
	if r.Method == "HEAD" {
		return
	}
	p.app.live.Add(1)
	defer p.app.live.Add(-1)
	if err := media.Convert(r.Context(), w, x.movie, x.base, x.sync, x.width); err != nil {
		log.Print(err)
	}
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func (a *App) preparedDir() string { return filepath.Join(a.dir, "prepared") }

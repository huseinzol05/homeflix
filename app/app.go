// Package app is the Homeflix web page and its server.
package app

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/huseinzol05/homeflix/cast"
	"github.com/huseinzol05/homeflix/media"
	"github.com/huseinzol05/homeflix/subsearch"
	"github.com/huseinzol05/homeflix/torrents"
)

//go:embed web/index.html
var page []byte

type settings struct {
	Folders  []string           `json:"folders"`
	TV       cast.Device        `json:"tv"`
	SyncMS   int                `json:"syncMs"`
	Effects  int                `json:"effects"` // dB to add to the effects of surround sound
	Full4K   bool               `json:"full4K"`  // send 4K, which not every TV plays smoothly
	Progress map[string]float64 `json:"progress"`
	Watched  map[string]int64   `json:"watched"`  // when each movie was last played
	Seen     map[string]bool    `json:"seen"`     // played to the end
	StopEach bool               `json:"stopEach"` // do not go on to the next episode
	SubLang  string             `json:"subLang"`  // of subtitles to look for, such as eng
	FindSubs bool               `json:"findSubs"` // look for missing ones without being asked

	SoundLang string         `json:"soundLang"` // to play when a movie has several sound tracks
	Sounds    map[string]int `json:"sounds"`    // the stream that was chosen for a movie
	SubMS     map[string]int `json:"subMs"`     // how much later to show a subtitle; see subKey
	SubSize   int            `json:"subSize"`   // in percent; 0 is normal
	PIN       *lock          `json:"pin"`       // what other devices have to know
}

// App holds the library and the player.
type App struct {
	home       string
	dir, cache string
	lock       *os.File     // held while the program runs
	live       atomic.Int32 // conversions running for the TV and browsers
	player     *player
	viewers    *viewers
	torrents   *torrents.Manager
	rescan     chan struct{}
	subs       *subsearch.Client
	subOp      sync.Mutex                 // one search at a time
	subHad     map[string]map[string]bool // what was found before; needs subOp
	door       door
	Args       []string // how to start the program again at login

	mu       sync.Mutex
	set      settings
	movies   []*media.Movie
	fetching map[string]bool

	scanning bool
	prep     prep
	queue    []string
}

type prep struct {
	ID      string  `json:"id"`
	Done    float64 `json:"done"` // 0 to 1
	Waiting bool    `json:"waiting"`
	Error   string  `json:"error"`
	cancel  context.CancelFunc
}

// New loads the settings and starts reading the library.
func New() (*App, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	a := &App{home: home, dir: filepath.Join(home, "Library/Application Support/Homeflix"), cache: filepath.Join(home, "Library/Caches/Homeflix"), rescan: make(chan struct{}, 1), fetching: map[string]bool{}, subs: subsearch.New(), subHad: map[string]map[string]bool{}}
	for _, d := range []string{a.dir, a.cache, a.preparedDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	// Two at once would delete each other's conversions and settings.
	lock, err := os.OpenFile(filepath.Join(a.dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, errors.New("Homeflix is already running with other options. Stop it first")
	}
	a.lock = lock
	if b, err := os.ReadFile(a.settingsPath()); err == nil {
		if err := json.Unmarshal(b, &a.set); err != nil {
			return nil, fmt.Errorf("%s: %w", a.settingsPath(), err)
		}
	} else if !os.IsNotExist(err) { // going on without would also drop the PIN
		return nil, err
	}
	if len(a.set.Folders) == 0 {
		a.set.Folders = []string{filepath.Join(home, "Downloads"), filepath.Join(home, "Movies"), filepath.Join(home, "Desktop")}
	}
	if a.set.Progress == nil {
		a.set.Progress = map[string]float64{}
	}
	if a.set.Watched == nil {
		a.set.Watched = map[string]int64{}
	}
	if a.set.Seen == nil {
		a.set.Seen = map[string]bool{}
	}
	os.RemoveAll(a.liveDir()) // left by a crash
	a.player = &player{app: a}
	a.viewers = &viewers{app: a, list: map[string]*viewer{}}
	downloads := filepath.Join(home, "Downloads")
	if !contains(a.set.Folders, downloads) {
		downloads = a.set.Folders[0]
	}
	if a.torrents, err = torrents.New(downloads, filepath.Join(a.dir, "torrents"), wantFile, a.kick); err != nil {
		return nil, err
	}
	go func() {
		for range time.Tick(2 * time.Second) {
			a.torrents.Busy(a.player.state().Movie != "" || a.viewers.any())
		}
	}()
	go a.scanLoop()
	go a.player.watch()
	go a.viewers.tidy()
	go a.player.watchPower()
	go a.prepareLoop()
	go a.subsLoop()
	go func() { // also later: routers give out new addresses
		for ; ; time.Sleep(5 * time.Minute) {
			if a.player.state().Movie == "" {
				a.findTV(context.Background())
			}
		}
	}()
	return a, nil
}

// Close stops the downloads, which go on at the next start.
func (a *App) Close() {
	a.player.closeLive(nil)
	a.viewers.closeAll()
	a.player.endPairing(nil)
	a.torrents.Close()
}

// wantFile picks what a download saves: videos, except samples, and subtitles.
func wantFile(name string) bool {
	base := strings.ToLower(filepath.Base(name))
	if media.IsSubtitle(base) {
		return true
	}
	return media.IsVideo(base) && !sampleRE.MatchString(base)
}

var sampleRE = regexp.MustCompile(`(^|[ ._-])sample([ ._-]|$)`)

func contains(l []string, s string) bool {
	for _, v := range l {
		if v == s {
			return true
		}
	}
	return false
}

func (a *App) settingsPath() string { return filepath.Join(a.dir, "settings.json") }
func (a *App) cacheDir() string     { return a.cache }
func (a *App) tv() cast.Device      { a.mu.Lock(); defer a.mu.Unlock(); return a.set.TV }
func (a *App) sync() int            { a.mu.Lock(); defer a.mu.Unlock(); return a.set.SyncMS }

func (a *App) effects() int { a.mu.Lock(); defer a.mu.Unlock(); return a.set.Effects }

func (a *App) width() int { a.mu.Lock(); defer a.mu.Unlock(); return a.set.width() }

func (s *settings) width() int {
	if s.Full4K {
		return 3840
	}
	return 1920
}

// update changes the settings and saves them.
func (a *App) update(f func(*settings)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	f(&a.set)
	b, _ := json.MarshalIndent(a.set, "", "  ")
	tmp := a.settingsPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		log.Print(err)
		return err
	}
	err := os.Rename(tmp, a.settingsPath())
	if err != nil {
		log.Print(err)
	}
	return err
}

func (a *App) setProgress(id string, pos float64, seen bool) {
	a.update(func(s *settings) {
		if seen {
			s.Seen[id] = true
		}
		s.Progress[id] = pos
		s.Watched[id] = time.Now().Unix()
	})
}

// reached notes how far somebody watched m.
func (a *App) reached(m *media.Movie, pos float64) {
	seen := pos > m.Duration*0.96
	if seen {
		pos = 0
	}
	a.setProgress(m.ID, pos, seen)
}

// sound is the track of m to play: the one chosen for it, or else one in the
// language that was chosen last, or else the first.
func (s *settings) sound(m *media.Movie) int {
	if want, ok := s.Sounds[m.ID]; ok {
		if i := soundIndex(m, want); i >= 0 {
			return i
		}
	}
	if s.SoundLang != "" {
		for i, t := range m.Sounds {
			if !t.Extra && media.LanguageName(t.Language) == media.LanguageName(s.SoundLang) {
				return i
			}
		}
	}
	return 0
}

func (a *App) sound(m *media.Movie) int { a.mu.Lock(); defer a.mu.Unlock(); return a.set.sound(m) }

// soundIndex is the place of a stream in the sound tracks of m, or -1.
func soundIndex(m *media.Movie, stream int) int {
	for i, t := range m.Sounds {
		if t.Stream == stream {
			return i
		}
	}
	return -1
}

// soundAfter is the track for the episode n when x was played before it: the
// one chosen for n, or else one like that of x.
func (s *settings) soundAfter(x *session, n *media.Movie) int {
	if want, ok := s.Sounds[n.ID]; (!ok || soundIndex(n, want) < 0) && x.sound < len(x.movie.Sounds) {
		for i, t := range n.Sounds {
			if t.Label == x.movie.Sounds[x.sound].Label {
				return i
			}
		}
	}
	return s.sound(n)
}

func (a *App) soundAfter(x *session, n *media.Movie) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.set.soundAfter(x, n)
}

// heard is m with the sound track that will be played.
func (a *App) heard(m *media.Movie) *media.Movie { return m.WithSound(a.sound(m)) }

// next is the episode after m, or nil.
func (a *App) next(m *media.Movie) *media.Movie {
	a.mu.Lock()
	defer a.mu.Unlock()
	return following(m, a.all())
}

// following finds the episode after m. Specials lead to specials only, and the
// last regular episode leads nowhere.
func following(m *media.Movie, all []*media.Movie) *media.Movie {
	if m.Episode == nil {
		return nil
	}
	e, key := m.Episode, m.Episode.ShowKey()
	var best *media.Episode
	var found *media.Movie
	for _, c := range all {
		n := c.Episode
		if n == nil || (n.Season == 0) != (e.Season == 0) || n.ShowKey() != key ||
			n.Season < e.Season || n.Season == e.Season && n.Number <= max(e.Number, e.Last) {
			continue
		}
		if best == nil || n.Season < best.Season || n.Season == best.Season && n.Number < best.Number {
			best, found = n, c
		}
	}
	return found
}

func (a *App) goesOn() bool { a.mu.Lock(); defer a.mu.Unlock(); return !a.set.StopEach }

// findTV looks for the chosen TV, which may have got another address, or takes
// the only one there is when none was chosen. It reports whether that changed
// anything.
func (a *App) findTV(ctx context.Context) bool {
	found := cast.Discover(ctx, 2*time.Second)
	a.mu.Lock()
	cur := a.set.TV
	a.mu.Unlock()
	d, ok := cur.Match(found)
	if cur.Addr == "" && len(found) == 1 {
		d, ok = found[0], true
	}
	if !ok {
		return false
	}
	if d.MAC = cast.HardwareAddr(d.Addr); d.MAC == "" {
		d.MAC = cur.MAC
	}
	if d == cur {
		return false
	}
	kept := false
	a.update(func(s *settings) {
		if kept = s.TV == cur; kept { // somebody may have chosen another one meanwhile
			s.TV = d
		}
	})
	return kept && d.Addr != cur.Addr
}

func (a *App) scanLoop() {
	t := time.NewTicker(5 * time.Minute)
	tried := map[string]bool{}
	for {
		a.scan()
		a.mu.Lock()
		a.scanning = false
		a.mu.Unlock()
		a.mu.Lock()
		movies := a.movies
		a.mu.Unlock()
		for _, m := range movies {
			key := fmt.Sprint(m.ID, m.Modified)
			if tried[key] || m.Remote || a.live.Load() > 0 {
				continue
			}
			tried[key] = true
			if err := media.WarmVTT(context.Background(), m, a.cache); err != nil {
				log.Print(err)
			}
		}
		select {
		case <-t.C:
		case <-a.rescan:
		}
	}
}

func (a *App) scan() {
	a.mu.Lock()
	a.scanning = true
	folders := append([]string{}, a.set.Folders...)
	folders = append(folders, media.DriveFolders(a.home)...)
	known := map[string]*media.Movie{}
	for _, m := range a.movies {
		known[m.Path] = m
	}
	a.mu.Unlock()
	list := []*media.Movie{}
	for _, p := range media.Find(folders) {
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		m := known[p]
		if m == nil || m.Size != st.Size() || m.Modified != st.ModTime().Unix() {
			if m, err = media.Probe(context.Background(), p); err != nil {
				log.Print(err) // often a download that is not finished
				continue
			}
		} else {
			fresh := *m // others may be reading the old one
			fresh.RefreshSidecars()
			m = &fresh
		}
		list = append(list, m)
	}
	a.mu.Lock()
	for _, m := range list {
		a.addFound(m) // now, as some may have been found during the scan
	}
	a.movies = list
	a.mu.Unlock()
}

// all lists every movie. a.mu must be held.
func (a *App) all() []*media.Movie {
	return append([]*media.Movie{}, a.movies...)
}

func (a *App) movie(id string) *media.Movie {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, m := range a.all() {
		if m.ID == id {
			return m
		}
	}
	return nil
}

// prepareLoop converts queued movies one by one and holds while the TV needs the
// video hardware for a live stream.
func (a *App) prepareLoop() {
	for ; ; time.Sleep(time.Second) {
		a.mu.Lock()
		if len(a.queue) == 0 {
			a.mu.Unlock()
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		id := a.queue[0]
		a.queue = a.queue[1:]
		a.prep = prep{ID: id, cancel: cancel}
		a.mu.Unlock()
		m, width := a.movie(id), a.width()
		if m == nil {
			cancel()
			a.mu.Lock()
			a.prep = prep{}
			a.mu.Unlock()
			continue
		}
		finished := make(chan struct{})
		m = a.heard(m)
		err := media.Prepare(ctx, m, a.preparedDir(), width, func(proc *os.Process) {
			go a.holdWhileLive(proc, finished)
		}, func(sec float64) {
			a.mu.Lock()
			a.prep.Done = sec / max(m.Duration, 1)
			a.mu.Unlock()
		})
		close(finished)
		a.mu.Lock()
		if err == nil && ctx.Err() != nil { // cancelled just as it finished
			os.Remove(media.PreparedPath(m, a.preparedDir(), width))
		}
		cancel()
		a.prep = prep{}
		if err != nil && !errors.Is(err, context.Canceled) {
			a.prep.Error = err.Error()
		}
		a.mu.Unlock()
	}
}

func (a *App) holdWhileLive(proc *os.Process, finished <-chan struct{}) {
	held := false
	for {
		select {
		case <-finished:
			return
		case <-time.After(300 * time.Millisecond):
		}
		if live := a.live.Load() > 0; live != held {
			sig := syscall.SIGCONT
			if live {
				sig = syscall.SIGSTOP
			}
			if proc.Signal(sig) != nil {
				return
			}
			held = live
			a.mu.Lock()
			a.prep.Waiting = held
			a.mu.Unlock()
		}
	}
}

func (a *App) prepare(id string) error {
	m := a.movie(id)
	if m == nil {
		return errors.New("that movie is gone")
	}
	a.mu.Lock()
	waiting := append([]string{a.prep.ID}, a.queue...)
	rate := 8.3e6 / 8
	if a.set.Full4K {
		rate = 12.3e6 / 8
	}
	a.mu.Unlock()
	need := uint64(m.Duration*rate) * 2 // ffmpeg rewrites the file at the end
	for _, q := range waiting {
		if w := a.movie(q); w != nil && q != id {
			need += uint64(w.Duration * rate)
		}
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(a.preparedDir(), &fs); err == nil && fs.Bavail*uint64(fs.Bsize) < need+5<<30 {
		return fmt.Errorf("not enough disk space: this needs up to %d GB free", (need+5<<30)>>30)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.prep.ID == id {
		return nil
	}
	for _, q := range a.queue {
		if q == id {
			return nil
		}
	}
	a.queue = append(a.queue, id)
	return nil
}

func (a *App) unprepare(id string) error {
	a.mu.Lock()
	if a.prep.ID == id {
		a.prep.cancel()
	}
	for i, q := range a.queue {
		if q == id {
			a.queue = append(a.queue[:i:i], a.queue[i+1:]...)
			break
		}
	}
	a.mu.Unlock()
	m := a.movie(id)
	if m == nil {
		return nil
	}
	if s := a.player.state(); s.Movie == id {
		return errors.New("stop the movie first")
	}
	for i := range max(len(m.Sounds), 1) {
		if err := os.Remove(media.PreparedPath(m.WithSound(i), a.preparedDir(), a.width())); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

type card struct {
	*media.Movie
	Folder   string  `json:"folder"`
	Progress float64 `json:"progress"`
	Watched  int64   `json:"watched"`
	Seen     bool    `json:"seen"`
	Show     string  `json:"showKey"`
	Next     string  `json:"next"`   // ID of the next episode
	Direct   bool    `json:"direct"` // plays as it is at the chosen quality
	Prepared bool    `json:"prepared"`
	Queued   bool    `json:"queued"`
	Sound    int     `json:"sound"` // the stream that will be played
}

// Handler serves the page, its API and the movies for browsers.
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; frame-ancestors 'none'")
		w.Write(page)
	})
	mux.HandleFunc("GET /art/{id}", func(w http.ResponseWriter, r *http.Request) {
		m := a.movie(r.PathValue("id"))
		if m == nil {
			http.NotFound(w, r)
			return
		}
		path, err := a.art(r.Context(), m)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set("Cache-Control", "max-age=86400")
		http.ServeFile(w, r, path)
	})
	mux.HandleFunc("GET /watch/{key}/{name}", a.viewers.serve)
	mux.HandleFunc("GET /api/library", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		cards := []card{}
		all := a.all()
		for _, m := range all {
			heard := m.WithSound(a.set.sound(m))
			c := card{Movie: m, Folder: filepath.Base(filepath.Dir(m.Path)), Progress: a.set.Progress[m.ID], Watched: a.set.Watched[m.ID], Prepared: exists(media.PreparedPath(heard, a.preparedDir(), a.set.width()))}
			c.Seen = a.set.Seen[m.ID]
			if m.Episode != nil {
				c.Show = m.Episode.ShowKey()
				if n := following(m, all); n != nil {
					c.Next = n.ID
				}
			}
			if len(m.Sounds) > 0 {
				c.Sound = m.Sounds[heard.Sound].Stream
			}
			c.Direct = heard.Direct && m.Width <= a.set.width()
			for _, q := range a.queue {
				c.Queued = c.Queued || q == m.ID
			}
			cards = append(cards, c)
		}
		out := map[string]any{"movies": cards, "scanning": a.scanning, "folders": a.set.Folders}
		a.mu.Unlock()
		out["drive"] = len(media.DriveFolders(a.home)) > 0
		reply(w, out, nil)
	})
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		s := a.player.state()
		a.mu.Lock()
		out := map[string]any{"player": s, "tv": a.set.TV, "prep": a.prep, "syncMs": a.set.SyncMS, "effects": a.set.Effects, "full4K": a.set.Full4K, "goOn": !a.set.StopEach, "owner": onThisMac(r), "subLang": a.set.subLang(), "findSubs": a.set.FindSubs, "subSize": a.set.subSize(), "pin": a.set.PIN != nil}
		a.mu.Unlock()
		if onThisMac(r) {
			out["login"] = a.startsAtLogin()
		}
		reply(w, out, nil)
	})
	mux.HandleFunc("GET /api/downloads", func(w http.ResponseWriter, r *http.Request) {
		account := any(a.torrents.Account())
		if !onThisMac(r) { // with the sign-in code somebody else could take the account
			account = struct{}{}
		}
		reply(w, map[string]any{"items": a.torrents.Views(), "debrid": account}, nil)
	})
	mux.HandleFunc("GET /api/tvs", func(w http.ResponseWriter, r *http.Request) {
		reply(w, cast.Discover(r.Context(), 2*time.Second), nil)
	})
	mux.HandleFunc("POST /api/{action}", a.action)
	return guard(a.locked(mux))
}

var artGate = make(chan struct{}, 2)

func (a *App) art(ctx context.Context, m *media.Movie) (string, error) {
	artGate <- struct{}{}
	defer func() { <-artGate }()
	return media.Art(ctx, m, a.cache)
}

func (a *App) action(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID     string  `json:"id"`
		Start  float64 `json:"start"`
		Track  string  `json:"track"` // the subtitle, or "" for none
		Value  float64 `json:"value"`
		Name   string  `json:"name"`
		Addr   string  `json:"addr"`
		Folder string  `json:"folder"`
		Link   string  `json:"link"`
		Pin    string  `json:"pin"`
		File   []byte  `json:"file"` // a .torrent file
		// Convert the movie, as the browser could not play the file.
		Convert bool `json:"convert"`
		// TV applies a change to the movie on the TV as well.
		TV bool `json:"tv"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20)).Decode(&in); err != nil {
		http.Error(w, "bad request", 400)
		return
	}
	if ownerOnly[r.PathValue("action")] && !onThisMac(r) {
		http.Error(w, "only at http://localhost on the Mac itself", http.StatusForbidden)
		return
	}
	p := a.player
	simple := func(f func(context.Context, *cast.Client) error) error {
		return p.change("", func(ctx context.Context, c *cast.Client, _ *session) (bool, error) { return false, f(ctx, c) })
	}
	var err error
	switch r.PathValue("action") {
	case "play":
		m := a.movie(in.ID)
		if m == nil {
			err = errors.New("that movie is gone")
			break
		}
		err = p.play(m, in.Start, subIndex(m, in.Track))
	case "watch":
		m := a.movie(in.ID)
		if m == nil {
			err = errors.New("that movie is gone")
			break
		}
		x, e := a.viewers.open(r.Context(), m, min(max(in.Start, 0), m.Duration), in.Convert)
		reply(w, x, e)
		return
	case "watching":
		err = a.viewers.watching(in.ID, in.Value)
	case "unwatch":
		a.viewers.leave(in.ID, in.Value)
	case "pause":
		err = p.change("", func(ctx context.Context, c *cast.Client, x *session) (bool, error) {
			x.paused = true
			return false, c.Pause(ctx)
		})
	case "resume":
		err = p.change("", func(ctx context.Context, c *cast.Client, x *session) (bool, error) {
			x.paused = false
			return false, c.Play(ctx)
		})
	case "seek":
		err = p.seek(in.Value)
	case "next":
		err = p.change("Starting the next episode", func(_ context.Context, _ *cast.Client, x *session) (bool, error) {
			n := a.next(x.movie)
			if n == nil {
				return false, errors.New("this is the last episode")
			}
			p.save()
			x.turnTo(n, a.soundAfter(x, n))
			x.paused = false
			return true, nil
		})
	case "findsub":
		m := a.movie(in.ID)
		if m == nil || !langRE.MatchString(in.Name) {
			err = errors.New("that movie is gone")
			break
		}
		err = a.findSub(r.Context(), m.ID, in.Name, false)
	case "sublang":
		if langRE.MatchString(in.Name) {
			a.update(func(s *settings) { s.SubLang = in.Name })
		}
	case "autosubs":
		a.update(func(s *settings) { s.FindSubs = in.Value != 0 })
	case "goon":
		a.update(func(s *settings) { s.StopEach = in.Value == 0 })
	case "stop":
		err = p.stop()
	case "volume":
		err = simple(func(ctx context.Context, c *cast.Client) error { return c.SetVolume(ctx, in.Value) })
	case "rate":
		err = p.change("", func(ctx context.Context, c *cast.Client, x *session) (bool, error) {
			x.rate = min(max(in.Value, 0.5), 2)
			return false, c.Rate(ctx, x.rate)
		})
	case "subtitle":
		err = p.change("Changing subtitles", func(_ context.Context, _ *cast.Client, x *session) (bool, error) {
			if m := a.movie(x.movie.ID); m != nil && m.Modified == x.movie.Modified {
				x.movie = m // with the subtitles that were found since
			}
			if x.sub = subIndex(x.movie, in.Track); x.sub < 0 && in.Track != "" {
				return false, errors.New("no such subtitle")
			}
			return true, nil
		})
	case "sync":
		ms := int(min(max(in.Value, -2000), 2000))
		a.update(func(s *settings) { s.SyncMS = ms })
		if p.state().Movie != "" {
			err = p.change("Moving the sound", func(_ context.Context, _ *cast.Client, x *session) (bool, error) { x.sync = ms; return true, nil })
		}
	case "effects":
		if in.Value != -4 && in.Value != 0 && in.Value != 3 && in.Value != 6 { // what the page offers
			err = errors.New("no such setting for the effects")
			break
		}
		a.update(func(s *settings) { s.Effects = int(in.Value) })
		if p.state().Movie != "" {
			err = p.change("Changing the effects", func(_ context.Context, _ *cast.Client, x *session) (bool, error) {
				return x.source().Channels > 2 && x.fx != a.effects(), nil
			})
		}
	case "sound":
		m := a.movie(in.ID)
		if m == nil {
			err = errors.New("that movie is gone")
			break
		}
		at := soundIndex(m, int(in.Value))
		if at < 0 {
			err = errors.New("no such sound track")
			break
		}
		a.update(func(s *settings) {
			if s.Sounds == nil {
				s.Sounds = map[string]int{}
			}
			s.Sounds[m.ID] = m.Sounds[at].Stream
			if t := m.Sounds[at]; !t.Extra && t.Language != "" && t.Language != "und" {
				s.SoundLang = t.Language
			}
		})
		if in.TV && p.state().Movie == m.ID {
			err = p.change("Changing the sound track", func(_ context.Context, _ *cast.Client, x *session) (bool, error) {
				// The file may have been replaced since this session began.
				i := soundIndex(x.movie, int(in.Value))
				if x.movie.ID != m.ID || i < 0 || x.sound == i {
					return false, nil
				}
				x.sound = i
				return true, nil
			})
		}
	case "subtime":
		m := a.movie(in.ID)
		if m == nil || subIndex(m, in.Track) < 0 {
			err = errors.New("no such subtitle")
			break
		}
		ms := int(math.Round(min(max(in.Value, -30000), 30000)/250)) * 250
		a.update(func(s *settings) {
			if s.SubMS == nil {
				s.SubMS = map[string]int{}
			}
			if s.SubMS[subKey(m, in.Track)] = ms; ms == 0 {
				delete(s.SubMS, subKey(m, in.Track))
			}
		})
		if s := p.state(); in.TV && s.Movie == m.ID && s.Sub == in.Track {
			err = p.change("Moving the subtitles", func(_ context.Context, _ *cast.Client, x *session) (bool, error) {
				return x.movie.ID == m.ID && x.sub >= 0 && track(x.movie.Subs[x.sub]) == in.Track && x.subMS != ms, nil
			})
		}
	case "subsize":
		n := int(in.Value)
		if n != 75 && n != 100 && n != 130 && n != 160 { // what the page offers
			err = errors.New("no such size for the subtitles")
			break
		}
		a.update(func(s *settings) { s.SubSize = n })
		if p.state().Sub != "" {
			err = simple(func(ctx context.Context, c *cast.Client) error { return c.SubtitleScale(ctx, float64(n)/100) })
		}
	case "setpin":
		err = a.setPIN(in.Pin)
	case "login":
		err = a.startAtLogin(in.Value != 0)
	case "quality":
		a.update(func(s *settings) { s.Full4K = in.Value > 1920 })
		if p.state().Movie != "" {
			err = p.change("Changing quality", func(context.Context, *cast.Client, *session) (bool, error) { return true, nil })
		}
	case "tv":
		host, port, e := net.SplitHostPort(in.Addr)
		if ip := net.ParseIP(host); e != nil || ip == nil || !ip.IsPrivate() {
			err = errors.New("not a TV on this network")
			break
		}
		if _, e := strconv.ParseUint(port, 10, 16); e != nil {
			err = e
			break
		}
		err = p.choose(cast.Device{Name: in.Name, Addr: in.Addr, ID: in.ID})
	case "power":
		pair, e := p.power()
		reply(w, map[string]bool{"ok": true, "pair": pair}, e)
		return
	case "wake":
		mac, e := net.ParseMAC(strings.TrimSpace(in.Addr))
		if e != nil || len(mac) != 6 {
			err = errors.New("the address looks like 12:34:56:78:9A:BC")
			break
		}
		a.update(func(s *settings) { s.TV.MAC = mac.String() })
	case "pair":
		err = p.pair(in.Pin)
	case "prepare":
		err = a.prepare(in.ID)
	case "unprepare":
		err = a.unprepare(in.ID)
	case "download":
		if len(in.File) > 0 {
			err = a.torrents.AddFile(in.File)
		} else {
			err = a.torrents.AddMagnet(in.Link)
		}
	case "downloadpause":
		err = a.torrents.Pause(in.ID)
	case "downloadresume":
		err = a.torrents.Resume(in.ID)
	case "downloaddirect":
		err = a.torrents.Direct(in.ID)
	case "downloadremove":
		err = a.torrents.Remove(in.ID)
	case "debridconnect":
		err = a.torrents.SignIn(r.Context())
	case "debriddisconnect":
		a.torrents.SignOut()
	case "rescan":
		a.kick()
	case "addfolder":
		err = a.addFolder(r.Context())
	case "removefolder":
		a.update(func(s *settings) {
			keep := []string{}
			for _, f := range s.Folders {
				if f != in.Folder {
					keep = append(keep, f)
				}
			}
			s.Folders = keep
		})
		a.kick()
	default:
		http.NotFound(w, r)
		return
	}
	reply(w, map[string]bool{"ok": true}, err)
}

func (a *App) kick() {
	select {
	case a.rescan <- struct{}{}:
	default:
	}
}

// addFolder asks with the Mac's own folder window.
func (a *App) addFolder(ctx context.Context) error {
	out, err := exec.CommandContext(ctx, "osascript", "-e", `POSIX path of (choose folder with prompt "Choose a folder with movies")`).Output()
	if err != nil {
		return nil // cancelled
	}
	folder := filepath.Clean(strings.TrimSpace(string(out)))
	a.update(func(s *settings) {
		for _, f := range s.Folders {
			if f == folder {
				return
			}
		}
		s.Folders = append(s.Folders, folder)
	})
	a.kick()
	return nil
}

func reply(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		v = map[string]string{"error": err.Error()}
	}
	json.NewEncoder(w).Encode(v)
}

// ownerOnly are the actions for somebody at the Mac: its folders, the window
// that opens on its screen, its Real-Debrid account, and who may come in.
var ownerOnly = map[string]bool{"addfolder": true, "removefolder": true, "debridconnect": true, "debriddisconnect": true, "setpin": true, "login": true}

func onThisMac(r *http.Request) bool {
	return address(r.RemoteAddr).IsLoopback()
}

// tailnet is the range of addresses that Tailscale gives out.
var tailnet = netip.MustParsePrefix("100.64.0.0/10")

// address is the one a request came from.
func address(remote string) netip.Addr {
	a, _ := netip.ParseAddrPort(remote)
	return a.Addr().Unmap().WithZone("")
}

// nearby reports whether an address is of this computer or a private network.
func nearby(remote string) bool {
	ip := address(remote)
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || tailnet.Contains(ip)
}

// bonjour is the name of this Mac on its network, such as my-mac.local.
var bonjour = sync.OnceValue(func() string {
	out, err := exec.Command("scutil", "--get", "LocalHostName").Output()
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(string(out))) + ".local"
})

// ours reports whether the page was opened by an address or by this computer's
// own name. Others can point a name of theirs at this computer, and a web page
// must not get in with it.
func ours(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(host)
	return host == "localhost" || net.ParseIP(host) != nil || strings.HasSuffix(host, ".local") && host == bonjour()
}

// guard turns away the internet and other web pages open in the browser.
func guard(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !nearby(r.RemoteAddr) || !ours(r.Host) ||
			r.Method != "GET" && r.Method != "HEAD" && (r.Header.Get("Origin") != "http://"+r.Host || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json")) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

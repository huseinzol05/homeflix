package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/huseinzol05/homeflix/media"
)

const (
	maxConverting = 3                // browsers that can watch a converted movie at once
	viewerIdle    = 5 * time.Minute  // a browser that was paused or closed that long is dropped
	viewerQuiet   = 30 * time.Second // and that long, when another one needs its place
)

// viewer is one movie that is watched in a browser.
type viewer struct {
	movie  *media.Movie
	live   *media.Live // nil when the browser gets the file as it is
	active time.Time   // when it last said that it was playing
	left   bool        // it is being closed
}

// viewers are the browsers that watch a movie. They are apart from the player,
// so the TV can play something else meanwhile.
type viewers struct {
	app  *App
	op   sync.Mutex // one start at a time
	save sync.Mutex // one report of a position at a time; taken before mu
	mu   sync.Mutex
	list map[string]*viewer
	shut bool // the program ends
}

// webSub is a subtitle that the browser can have at once.
type webSub struct {
	Index    int    `json:"index"`
	Label    string `json:"label"`
	Language string `json:"language"`
	Track    string `json:"track"`
	MS       int    `json:"ms"` // how much later it is shown
}

type webMovie struct {
	Key  string   `json:"key"` // names the viewer, and is part of the movie's address
	HLS  bool     `json:"hls"` // there is a movie.m3u8 as well
	Subs []webSub `json:"subs"`
}

// open gets m ready for a browser. With convert it is converted even when the
// file looks like one that browsers play.
func (v *viewers) open(ctx context.Context, m *media.Movie, start float64, convert bool) (*webMovie, error) {
	m = v.app.heard(m)
	x := &viewer{movie: m}
	if !m.Web || convert {
		v.op.Lock()
		defer v.op.Unlock()
		if !v.room() {
			return nil, errors.New("too many browsers are watching a movie that has to be converted. Close one of them first")
		}
		quick, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		l, err := media.NewLive(quick, m.WithEffects(v.app.effects()), 0, 1920, start, v.app.liveDir(), true)
		if err != nil {
			log.Printf("cannot convert %q for a browser: %v", m.Title, err)
			return nil, errors.New("this movie could not be converted for the browser")
		}
		x.live = l
		v.app.live.Add(1)
	}
	discard := func() {
		if x.live != nil {
			x.live.Close()
			v.app.live.Add(-1)
		}
	}
	b := make([]byte, 12)
	rand.Read(b)
	out := &webMovie{Key: hex.EncodeToString(b), HLS: x.live != nil, Subs: []webSub{}}
	slow := false
	for i, s := range m.Subs {
		if media.QuickVTT(m, s, v.app.cacheDir()) {
			out.Subs = append(out.Subs, webSub{i, s.Label, s.Language, track(s), v.app.subMS(m, track(s))})
		} else {
			slow = true
		}
	}
	if slow {
		v.app.fetchSubs(m) // there the next time
	}
	x.active = time.Now()
	v.mu.Lock()
	if v.shut || ctx.Err() != nil { // nobody is there to get the key
		v.mu.Unlock()
		discard()
		return nil, errors.New("the browser went away")
	}
	v.list[out.Key] = x
	v.mu.Unlock()
	log.Printf("a browser watches %q from %.0fs (converted: %t)", m.Title, start, x.live != nil)
	return out, nil
}

// room reports whether one more movie can be converted, and drops the browser
// that has been quiet for longest if that is needed.
func (v *viewers) room() bool {
	v.mu.Lock()
	n, oldest := 0, ""
	for key, x := range v.list {
		if x.live == nil {
			continue
		}
		if n++; oldest == "" || x.active.Before(v.list[oldest].active) {
			oldest = key
		}
	}
	full := n >= maxConverting
	quiet := full && time.Since(v.list[oldest].active) > viewerQuiet
	v.mu.Unlock()
	if quiet {
		v.close(oldest)
	}
	return !full || quiet
}

func (v *viewers) get(key string) *viewer {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.list[key]
}

// watching notes that a browser plays and where it is.
func (v *viewers) watching(key string, pos float64) error { return v.report(key, pos, false) }

// leave saves the last position. A report that arrives after it changes nothing.
func (v *viewers) leave(key string, pos float64) { v.report(key, pos, true) }

func (v *viewers) report(key string, pos float64, last bool) error {
	if last {
		defer v.close(key)
	}
	v.save.Lock()
	defer v.save.Unlock()
	v.mu.Lock()
	x := v.list[key]
	if x != nil {
		if x.active = time.Now(); x.left {
			x = nil
		} else {
			x.left = last
		}
	}
	v.mu.Unlock()
	if x == nil {
		return errors.New("this movie was closed")
	}
	if pos >= 0 {
		v.app.reached(x.movie, pos)
	}
	return nil
}

func (v *viewers) close(key string) {
	v.mu.Lock()
	x := v.list[key]
	delete(v.list, key)
	v.mu.Unlock()
	if x != nil && x.live != nil {
		x.live.Close()
		v.app.live.Add(-1)
	}
}

func (v *viewers) closeAll() {
	v.mu.Lock()
	v.shut = true
	keys := []string{}
	for key := range v.list {
		keys = append(keys, key)
	}
	v.mu.Unlock()
	for _, key := range keys {
		v.close(key)
	}
}

func (v *viewers) any() bool { v.mu.Lock(); defer v.mu.Unlock(); return len(v.list) > 0 }

// tidy drops browsers that went away without saying so. They ask again by
// themselves when somebody presses play after a long pause.
func (v *viewers) tidy() {
	for range time.Tick(20 * time.Second) {
		v.mu.Lock()
		gone := []string{}
		for key, x := range v.list {
			if time.Since(x.active) > viewerIdle {
				gone = append(gone, key)
			}
		}
		v.mu.Unlock()
		for _, key := range gone {
			v.close(key)
		}
	}
}

// serve sends the movie and its subtitles to the browser that opened it.
func (v *viewers) serve(w http.ResponseWriter, r *http.Request) {
	x := v.get(r.PathValue("key"))
	if x == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	name := r.PathValue("name")
	if n, ok := strings.CutSuffix(name, ".vtt"); ok {
		i, err := strconv.Atoi(n)
		if err != nil || i < 0 || i >= len(x.movie.Subs) {
			http.NotFound(w, r)
			return
		}
		b, err := media.VTT(r.Context(), x.movie, x.movie.Subs[i], v.app.cacheDir())
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if ms := v.app.subMS(x.movie, track(x.movie.Subs[i])); ms != 0 {
			b = media.Shift(b, -float64(ms)/1000)
		}
		w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
		w.Write(b)
		return
	}
	if x.live != nil && name != "movie.mp4" {
		serveHLS(w, r, x.live, name)
		return
	}
	if name != "movie.mp4" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "video/mp4")
	if x.live != nil {
		f := x.live.Open(r.Context())
		defer f.Close()
		http.ServeContent(w, r, "", time.Time{}, f)
		return
	}
	f, err := os.Open(x.movie.Path)
	if err != nil {
		http.Error(w, "the movie file is gone", 404)
		return
	}
	defer f.Close()
	http.ServeContent(w, r, "", time.Time{}, f)
}

// serveHLS sends a converted movie in pieces, for Safari and everything on an
// iPhone or iPad.
func serveHLS(w http.ResponseWriter, r *http.Request, l *media.Live, name string) {
	kind, b := "video/mp4", []byte(nil)
	if n, ok := strings.CutSuffix(name, ".m4s"); ok {
		k, err := strconv.Atoi(n)
		if err == nil {
			b, err = l.Piece(r.Context(), k)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
	} else if name == "init.mp4" {
		b = l.Init()
	} else if name == "movie.m3u8" {
		kind, b = "application/vnd.apple.mpegurl", l.Playlist()
	} else {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", kind)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
}

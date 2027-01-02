package app

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/huseinzol05/homeflix/media"
)

func clip(t *testing.T, name string, args ...string) *media.Movie {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	a := append([]string{"-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc=size=320x180:rate=24:duration=6", "-f", "lavfi", "-i", "sine=duration=6", "-pix_fmt", "yuv420p"}, args...)
	if b, err := exec.Command("ffmpeg", append(a, path)...).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	m, err := media.Probe(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestWatch(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	a := &App{dir: t.TempDir(), cache: t.TempDir(), fetching: map[string]bool{}}
	a.set.Progress, a.set.Watched, a.set.Seen = map[string]float64{}, map[string]int64{}, map[string]bool{}
	a.viewers = &viewers{app: a, list: map[string]*viewer{}}
	defer a.viewers.closeAll()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /watch/{key}/{name}", a.viewers.serve)
	get := func(key, rng string) (int, []byte) {
		r := httptest.NewRequest("GET", "/watch/"+key+"/movie.mp4", nil)
		r.Header.Set("Range", rng)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		b, _ := io.ReadAll(w.Body)
		return w.Code, b
	}
	ctx := context.Background()

	asIs := clip(t, "surround.mp4", "-c:v", "libx264", "-c:a", "aac", "-ac", "6")
	if !asIs.Web || asIs.Direct {
		t.Errorf("surround sound is for browsers (%t) and not for the TV (%t)", asIs.Web, asIs.Direct)
	}
	if m := clip(t, "sound first.mp4", "-map", "1:a", "-map", "0:v", "-c:v", "libx264", "-c:a", "aac", "-ac", "6"); !m.Web {
		t.Error("the order of the tracks does not matter")
	}
	o, err := a.viewers.open(ctx, asIs, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	file, _ := os.ReadFile(asIs.Path)
	if code, b := get(o.Key, "bytes=100-299"); code != 206 || !bytes.Equal(b, file[100:300]) {
		t.Errorf("got %d and %d bytes", code, len(b))
	}
	if a.live.Load() != 0 {
		t.Error("nothing has to be converted for this one")
	}

	mkv := clip(t, "film.mkv", "-c:v", "libx264", "-c:a", "aac")
	if mkv.Web {
		t.Error("browsers do not play MKV")
	}
	keys := []string{}
	for range maxConverting {
		o, err := a.viewers.open(ctx, mkv, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, o.Key)
	}
	if code, b := get(keys[0], "bytes=0-999"); code != 206 || len(b) != 1000 || string(b[4:8]) != "ftyp" {
		t.Errorf("got %d and %d bytes", code, len(b))
	}
	if _, err := a.viewers.open(ctx, mkv, 0, false); err == nil {
		t.Error("there is a limit to what is converted at once")
	}
	a.viewers.get(keys[1]).active = time.Now().Add(-time.Minute)
	if _, err := a.viewers.open(ctx, mkv, 0, false); err != nil || a.viewers.get(keys[1]) != nil {
		t.Errorf("the one that is quiet has to make room: %v", err)
	}

	if err := a.viewers.watching(keys[0], 3); err != nil || a.set.Progress[mkv.ID] != 3 {
		t.Errorf("%v, at %v", err, a.set.Progress[mkv.ID])
	}
	a.viewers.watching(keys[0], mkv.Duration)
	if a.set.Progress[mkv.ID] != 0 || !a.set.Seen[mkv.ID] {
		t.Error("a movie that was watched to the end is seen")
	}
	a.viewers.closeAll()
	if code, _ := get(keys[0], "bytes=0-9"); code != 404 || a.live.Load() != 0 || a.viewers.any() {
		t.Errorf("closed, but got %d with %d conversions", code, a.live.Load())
	}
	a.viewers.shut = false
	o, err = a.viewers.open(ctx, asIs, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	a.viewers.leave(o.Key, 4)
	a.viewers.watching(o.Key, 2) // sent before, but arrives late
	if got := a.set.Progress[asIs.ID]; got != 4 {
		t.Errorf("the last position is 4, not %v", got)
	}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := a.viewers.open(gone, asIs, 0, false); err == nil || a.viewers.any() {
		t.Error("nobody is left to watch this one")
	}
	if a.viewers.watching(keys[0], 3) == nil {
		t.Error("the page has to hear that its movie was closed")
	}
}

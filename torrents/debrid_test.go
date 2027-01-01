package torrents

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDebrid behaves like the documented Real-Debrid API.
type fakeDebrid struct {
	*httptest.Server
	mu      sync.Mutex
	allowed bool   // the user typed the code
	access  string // the token that works now
	refuse  int    // error code for new torrents
	files   map[string][]byte
	order   []string
	picked  string
	polls   int
	cuts    int // downloads to break off halfway
	ranges  int
	deleted int
	hold    bool // never finish
}

func newFake(t *testing.T) *fakeDebrid {
	f := &fakeDebrid{access: "first"}
	say := func(w http.ResponseWriter, code int, v any) {
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(v)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /oauth/device/code", func(w http.ResponseWriter, r *http.Request) {
		say(w, 200, map[string]any{"device_code": "dev", "user_code": "ABCD", "interval": 0, "expires_in": 600, "verification_url": "https://real-debrid.com/device"})
	})
	mux.HandleFunc("GET /oauth/device/credentials", func(w http.ResponseWriter, r *http.Request) {
		if !f.allowed {
			say(w, 403, map[string]any{"error": "action_pending"})
			return
		}
		say(w, 200, map[string]any{"client_id": "mine", "client_secret": "hush"})
	})
	mux.HandleFunc("POST /oauth/token", func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("client_id") != "mine" || r.FormValue("client_secret") != "hush" || r.FormValue("code") != "dev" && r.FormValue("code") != "again" {
			say(w, 403, map[string]any{"error": "bad", "error_code": 9})
			return
		}
		say(w, 200, map[string]any{"access_token": f.access, "refresh_token": "again", "expires_in": 3600})
	})
	api := func(how string, h func(http.ResponseWriter, *http.Request)) {
		mux.HandleFunc(how, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+f.access {
				say(w, 401, map[string]any{"error": "bad_token", "error_code": 8})
				return
			}
			h(w, r)
		})
	}
	api("GET /api/user", func(w http.ResponseWriter, r *http.Request) {
		say(w, 200, map[string]any{"username": "someone", "type": "premium", "expiration": "2030-05-06T00:00:00.000Z"})
	})
	api("POST /api/torrents/addMagnet", func(w http.ResponseWriter, r *http.Request) {
		if f.refuse != 0 {
			say(w, 403, map[string]any{"error": "no", "error_code": f.refuse})
			return
		}
		f.picked, f.polls = "", 0
		say(w, 201, map[string]any{"id": "T1"})
	})
	api("GET /api/torrents/info/T1", func(w http.ResponseWriter, r *http.Request) {
		f.polls++
		status, files, links := "magnet_conversion", []map[string]any{}, []string{}
		if f.polls > 1 {
			status = "waiting_files_selection"
			for i, n := range f.order {
				sel := 0
				if strings.Contains(","+f.picked+",", fmt.Sprintf(",%d,", i+1)) {
					sel = 1
				}
				files = append(files, map[string]any{"id": i + 1, "path": n, "bytes": len(f.files[n]), "selected": sel})
			}
		}
		if f.picked != "" {
			status = "downloading"
			if f.polls > 5 && !f.hold {
				status = "downloaded"
				for i, n := range f.order {
					if files[i]["selected"] == 1 {
						links = append(links, "https://host/"+n)
					}
				}
			}
		}
		slices.Reverse(links)
		say(w, 200, map[string]any{"filename": "Example.Show.S01", "status": status, "progress": 40, "files": files, "links": links})
	})
	api("POST /api/torrents/selectFiles/T1", func(w http.ResponseWriter, r *http.Request) {
		f.picked = r.FormValue("files")
		w.WriteHeader(204)
	})
	api("DELETE /api/torrents/delete/T1", func(w http.ResponseWriter, r *http.Request) { f.deleted++; w.WriteHeader(204) })
	api("POST /api/unrestrict/link", func(w http.ResponseWriter, r *http.Request) {
		n := strings.TrimPrefix(r.FormValue("link"), "https://host/")
		say(w, 200, map[string]any{"filename": filepath.Base(n), "filesize": len(f.files[n]), "download": f.URL + "/file" + n})
	})
	mux.HandleFunc("GET /file/", func(w http.ResponseWriter, r *http.Request) {
		b := f.files[strings.TrimPrefix(r.URL.Path, "/file")]
		if r.Header.Get("Range") != "" {
			f.ranges++
		}
		if f.cuts > 0 {
			f.cuts--
			w.Header().Set("Content-Length", fmt.Sprint(len(b)))
			w.Write(b[:len(b)/2])
			return // the connection breaks
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
	})
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeDebrid) with(g func()) { f.mu.Lock(); defer f.mu.Unlock(); g() }

func TestDebrid(t *testing.T) {
	video := make([]byte, 3<<20+77)
	rand.Read(video)
	f := newFake(t)
	f.order = []string{"/a.exe", "/E01.mkv", "/Subs/E01.srt", "/E02.mkv"}
	f.files = map[string][]byte{"/a.exe": []byte("x"), "/E01.mkv": video, "/Subs/E01.srt": []byte("1\n"), "/E02.mkv": bytes.Repeat([]byte("b"), len(video))}
	f.cuts = 1

	dir, state := t.TempDir(), t.TempDir()
	want := func(n string) bool { return strings.HasSuffix(n, ".mkv") || strings.HasSuffix(n, ".srt") }
	finished := make(chan bool, 9)
	start := func() *Manager {
		m, err := open(dir, state, want, func() { finished <- true }, offline, func(d *debrid) {
			d.api, d.oauth = f.URL+"/api", f.URL+"/oauth"
			d.poll, d.retry = 20*time.Millisecond, 20*time.Millisecond
		})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := start()
	one := func() Item { return m.List()[0] }

	// Signing in, and giving up on it.
	if err := m.SignIn(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a := m.Account(); a.Code != "ABCD" || a.Connected || a.URL != "https://real-debrid.com/device" {
		t.Errorf("while signing in: %+v", a)
	}
	m.SignOut()
	f.with(func() { f.allowed = true })
	time.Sleep(100 * time.Millisecond)
	if m.Account() != (Account{}) {
		t.Error("a cancelled sign-in must not connect")
	}
	if err := m.SignIn(context.Background()); err != nil {
		t.Fatal(err)
	}
	wait(t, "sign-in", func() bool { return m.Account().Connected })
	if a := m.Account(); a.User != "someone" || a.Until != "2030-05-06" || a.Code != "" {
		t.Errorf("connected: %+v", a)
	}
	if st, err := os.Stat(filepath.Join(state, "realdebrid.json")); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("the keys must be private: %v %v", st, err)
	}

	// The token runs out and a download breaks off on the way.
	f.with(func() { f.access = "second" })
	link := "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=x"
	if err := m.AddMagnet(link); err != nil {
		t.Fatal(err)
	}
	select {
	case <-finished:
	case <-time.After(20 * time.Second):
		t.Fatalf("not finished: %+v", one())
	}
	if i := one(); !i.Done || i.Have != i.Size || i.Error != "" || i.Name != "Example.Show.S01" {
		t.Errorf("at the end: %+v", i)
	}
	for _, n := range f.order[1:] {
		if b, err := os.ReadFile(filepath.Join(dir, "Example.Show.S01", n)); err != nil || !bytes.Equal(b, f.files[n]) {
			t.Errorf("%s differs: %v", n, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "Example.Show.S01/a.exe")); err == nil {
		t.Error("only videos and subtitles may be saved")
	}
	f.with(func() {
		if f.ranges == 0 {
			t.Error("a broken download must go on where it stopped")
		}
		if m.client != nil {
			t.Error("Real-Debrid downloads must not open the torrent client")
		}
	})
	m.Remove(one().ID)

	// A refusal is shown and nothing goes to other peers by itself.
	f.with(func() { f.refuse = 35 })
	m.AddMagnet(link)
	wait(t, "refusal", func() bool { return one().Error != "" })
	if i := one(); !i.Paused || !i.Debrid || !strings.Contains(i.Error, "does not allow") {
		t.Errorf("refused: %+v", i)
	}
	if err := m.Direct(one().ID); err != nil {
		t.Fatal(err)
	}
	if i := one(); i.Debrid || i.Paused {
		t.Errorf("direct: %+v", i)
	}
	m.Remove(one().ID)

	// A restart goes on, and removing cleans up at Real-Debrid too.
	f.with(func() { f.refuse, f.hold = 0, true })
	m.AddMagnet(link)
	wait(t, "progress", func() bool { return strings.Contains(one().Note, "40%") })
	m.Close()
	m = start()
	wait(t, "progress after a restart", func() bool { return strings.Contains(one().Note, "40%") })
	defer m.Close()
	id := one().ID
	m.mu.Lock()
	worker := m.items[id].worker
	m.mu.Unlock()
	if err := m.Pause(one().ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-worker:
	default:
		t.Fatal("pause returned before worker exit")
	}
	m.mu.Lock()
	m.stall = 100 * time.Millisecond
	m.mu.Unlock()
	if err := m.Resume(one().ID); err != nil {
		t.Fatal(err)
	}
	wait(t, "stalled transfer", func() bool { return one().Paused && strings.Contains(one().Error, "No progress") })
	m.Remove(one().ID)
	wait(t, "deletion", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.deleted == 1 })
}

func TestPlace(t *testing.T) {
	for _, c := range []struct {
		name, file string
		single     bool
		want       string
	}{
		{"Show", "/S01/E01.mkv", false, "Show/S01/E01.mkv"},
		{"Film.mkv", "/Film.mkv", true, "Film.mkv"},
		{"Show", "/../../x.mkv", false, "Show/x.mkv"},
		{"a/../../b", "/x.mkv", false, "a-..-..-b/x.mkv"},
		{"..", "/x.mkv", false, ""},
	} {
		got, err := place(c.name, c.file, c.single)
		if got != c.want || (err != nil) != (c.want == "") {
			t.Errorf("place(%q, %q) = %q, %v", c.name, c.file, got, err)
		}
	}
}

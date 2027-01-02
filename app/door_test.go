package app

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/huseinzol05/homeflix/media"
)

func TestDoor(t *testing.T) {
	a := &App{dir: t.TempDir()}
	h := a.locked(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("inside")) }))
	ask := func(from, method, path, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.RemoteAddr = from
		for _, c := range cookies {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	const here, phone = "127.0.0.1:5000", "192.168.1.7:5000"
	if ask(phone, "GET", "/", "").Body.String() != "inside" {
		t.Error("without a PIN everybody gets in")
	}
	for _, bad := range []string{"123", "12345678901234", "12a4"} {
		if a.setPIN(bad) == nil {
			t.Errorf("%q is not a PIN", bad)
		}
	}
	if err := a.setPIN("2468"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(a.settingsPath()); strings.Contains(string(b), "2468") {
		t.Error("the PIN itself is not saved")
	}
	if ask(here, "GET", "/api/state", "").Code != 200 {
		t.Error("the Mac itself needs no PIN")
	}
	if w := ask(phone, "GET", "/", ""); w.Code != 401 || !strings.Contains(w.Body.String(), "Type the PIN") {
		t.Errorf("got %d %s", w.Code, w.Body)
	}
	for _, path := range []string{"/api/state", "/api/library", "/art/x", "/watch/x/movie.mp4"} {
		if w := ask(phone, "GET", path, ""); w.Code != 401 || strings.Contains(w.Body.String(), "inside") {
			t.Errorf("%s: got %d %s", path, w.Code, w.Body)
		}
	}
	if ask(phone, "POST", "/api/stop", "{}", &http.Cookie{Name: passCookie, Value: "guess"}).Code != 401 {
		t.Error("a made-up cookie got in")
	}
	w := ask(phone, "POST", "/api/enter", `{"pin":"2468"}`)
	if w.Code != 200 || len(w.Result().Cookies()) != 1 {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
	pass := w.Result().Cookies()[0]
	if !pass.HttpOnly || ask(phone, "POST", "/api/stop", "{}", pass).Body.String() != "inside" {
		t.Error("the right PIN has to let in")
	}
	for range freeTries {
		if w := ask(phone, "POST", "/api/enter", `{"pin":"0000"}`); w.Code == 200 || len(w.Result().Cookies()) > 0 {
			t.Fatal("a wrong PIN got in")
		}
	}
	if ask("192.168.1.8:5000", "POST", "/api/enter", `{"pin":"2468"}`).Code == 200 {
		t.Error("after many wrong PINs even the right one has to wait")
	}
	if ask(phone, "GET", "/", "", pass).Code != 200 {
		t.Error("who is in already stays in")
	}
	a.door.until = time.Now().Add(-time.Second)
	if ask(phone, "POST", "/api/enter", `{"pin":"2468"}`).Code != 200 {
		t.Error("the wait is over")
	}
	a.setPIN("1357")
	if ask(phone, "GET", "/", "", pass).Code != 401 {
		t.Error("a new PIN asks everybody again")
	}
	dir := a.dir
	a.dir = "/nowhere"
	if a.setPIN("") == nil || a.pin() == nil {
		t.Error("the PIN stays when the change cannot be saved")
	}
	a.dir = dir
	a.setPIN("")
	if ask(phone, "GET", "/", "").Code != 200 {
		t.Error("the PIN is off")
	}
}

func TestStartAtLogin(t *testing.T) {
	a := &App{home: t.TempDir()}
	path := filepath.Join(t.TempDir(), "a.plist")
	os.WriteFile(path, agent("/Users/me/A & B/homeflix", []string{"-host", "0.0.0.0"}, "/opt/bin:/bin", "/tmp/x.log"), 0o600)
	out, err := exec.Command("plutil", "-extract", "ProgramArguments", "json", "-o", "-", path).CombinedOutput()
	if got := strings.ReplaceAll(string(out), `\/`, "/"); err != nil || got != `["/Users/me/A & B/homeflix","-host","0.0.0.0"]` {
		t.Errorf("%v: %s", err, out)
	}
	if a.startsAtLogin() {
		t.Error("it is off until somebody switches it on")
	}
	os.MkdirAll(filepath.Dir(a.agentPath()), 0o700)
	os.WriteFile(a.agentPath(), nil, 0o600)
	if err := a.startAtLogin(false); err != nil || a.startsAtLogin() {
		t.Errorf("still on: %v", err)
	}
	if err := a.startAtLogin(false); err != nil {
		t.Error(err)
	}
}

func TestSoundChoice(t *testing.T) {
	m := &media.Movie{ID: "a", Sounds: []media.Sound{{Language: "jpn", Stream: 1}, {Language: "eng", Stream: 2, Extra: true}, {Language: "eng", Stream: 3}}}
	for want, s := range map[int]settings{
		0: {SoundLang: "fre"},
		2: {SoundLang: "en"}, // and not the commentary
		1: {SoundLang: "jpn", Sounds: map[string]int{"a": 2}},
	} {
		if got := s.sound(m); got != want {
			t.Errorf("%+v: got %d, not %d", s, got, want)
		}
	}
	x := session{movie: m, sound: 2, sub: -1}
	m.Sounds[2].Label = "English 5.1"
	n := &media.Movie{Sounds: []media.Sound{{Label: "English 5.1"}, {Label: "Japanese"}}}
	if got := (&settings{}).soundAfter(&x, n); got != 0 {
		t.Errorf("the next episode goes on with the same sound, not %d", got)
	}
	n.ID, n.Sounds[1].Stream = "b", 2
	if got := (&settings{Sounds: map[string]int{"b": 2}}).soundAfter(&x, n); got != 1 {
		t.Errorf("what was chosen for an episode comes first, not %d", got)
	}
	if got := (&settings{SoundLang: "may"}).soundAfter(&x, &media.Movie{Sounds: []media.Sound{{Label: "Tamil", Language: "tam"}, {Label: "Malay", Language: "may"}}}); got != 1 {
		t.Errorf("got %d", got)
	}
}

package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/huseinzol05/homeflix/media"
)

func TestGuard(t *testing.T) {
	h := guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	if bonjour() == "" {
		t.Skip("this computer has no Bonjour name")
	}
	const here, phone = "127.0.0.1:5000", "192.168.1.7:5000"
	for _, c := range []struct {
		from, method, host, origin, ctype string
		want                              int
	}{
		{here, "GET", "localhost:8484", "", "", 200},
		{here, "GET", "evil.example:8484", "", "", 403}, // DNS rebinding
		{here, "POST", "localhost:8484", "http://localhost:8484", "application/json", 200},
		{here, "POST", "localhost:8484", "http://evil.example", "application/json", 403},
		{here, "POST", "localhost:8484", "", "application/json", 403},
		{here, "POST", "localhost:8484", "http://localhost:8484", "text/plain", 403},
		{phone, "GET", "192.168.1.5:8484", "", "", 200},
		{phone, "GET", strings.ToUpper(bonjour()) + ":8484", "", "", 200},
		{phone, "GET", "other.local:8484", "", "", 403},
		{"[fe80::1%en0]:5000", "GET", "192.168.1.5:8484", "", "", 200},
		{phone, "GET", "evil.example:8484", "", "", 403},
		{phone, "POST", "192.168.1.5:8484", "http://192.168.1.5:8484", "application/json", 200},
		{phone, "POST", "192.168.1.5:8484", "http://evil.example", "application/json", 403},
		{"100.101.102.103:5000", "GET", "100.64.0.9:8484", "", "", 200}, // Tailscale
		{"203.0.113.9:5000", "GET", "192.168.1.5:8484", "", "", 403},    // the internet
	} {
		r := httptest.NewRequest(c.method, "/", strings.NewReader("{}"))
		r.RemoteAddr, r.Host = c.from, c.host
		r.Header.Set("Origin", c.origin)
		r.Header.Set("Content-Type", c.ctype)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("%+v: got %d", c, w.Code)
		}
	}
}

func TestOwnerOnly(t *testing.T) {
	a := &App{}
	for from, want := range map[string]int{"127.0.0.1:5000": 400, "192.168.1.7:5000": 403} {
		r := httptest.NewRequest("POST", "/api/removefolder", strings.NewReader("{}"))
		r.RemoteAddr = from
		r.SetPathValue("action", "removefolder")
		if want == 400 { // stops before it changes anything
			r.Body = http.NoBody
		}
		w := httptest.NewRecorder()
		if a.action(w, r); w.Code != want {
			t.Errorf("from %s: got %d, not %d", from, w.Code, want)
		}
	}
}

func TestNextEpisode(t *testing.T) {
	a := &App{}
	add := func(path string) *media.Movie {
		m := &media.Movie{ID: path, Path: path, Subs: []media.Subtitle{{Label: "French"}, {Label: "English"}}}
		m.SetName()
		a.movies = append(a.movies, m)
		return m
	}
	s2 := add("/m/Show.S02E01.mkv")
	e3 := add("/m/Show.S01E03.mkv")
	e1 := add("/m/Show.S01E01-E02.mkv")
	add("/m/Other.S01E04.mkv")
	both := add("/m/Show.S02E02-E03.mkv")
	add("/m/Show.S02E03.mkv")
	sp1, sp2 := add("/m/Show/Specials/01.mkv"), add("/m/Show/Specials/02.mkv")
	film := add("/m/Film.2020.mkv")
	for _, c := range []struct{ from, want *media.Movie }{{e1, e3}, {e3, s2}, {s2, both}, {both, nil}, {sp1, sp2}, {sp2, nil}, {film, nil}} {
		if got := a.next(c.from); got != c.want {
			t.Errorf("after %s: got %+v", c.from.Path, got)
		}
	}
	x := session{movie: e1, sub: 1, pos: 99}
	if x.turnTo(e3, 0); x.movie != e3 || x.sub != 1 || x.pos != 0 {
		t.Errorf("got %+v", x)
	}
}

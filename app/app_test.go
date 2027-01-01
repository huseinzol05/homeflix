package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/huseinzol05/homeflix/media"
)

func TestLocalOnly(t *testing.T) {
	h := local(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	for _, c := range []struct {
		method, host, origin, ctype string
		want                        int
	}{
		{"GET", "localhost:8484", "", "", 200},
		{"GET", "evil.example:8484", "", "", 403}, // DNS rebinding
		{"POST", "localhost:8484", "http://localhost:8484", "application/json", 200},
		{"POST", "localhost:8484", "http://evil.example", "application/json", 403},
		{"POST", "localhost:8484", "", "application/json", 403},
		{"POST", "localhost:8484", "http://localhost:8484", "text/plain", 403},
	} {
		r := httptest.NewRequest(c.method, "/", strings.NewReader("{}"))
		r.Host = c.host
		r.Header.Set("Origin", c.origin)
		r.Header.Set("Content-Type", c.ctype)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("%+v: got %d", c, w.Code)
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
	if x.turnTo(e3); x.movie != e3 || x.sub != 1 || x.pos != 0 {
		t.Errorf("got %+v", x)
	}
}

package subsearch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestMatch(t *testing.T) {
	list := []title{{"tt1", "The Harbour", "1999"}, {"tt2", "The Harbour", "2024"}, {"tt3", "Night Ferry: Part 1 - The Crossing", "2026"}, {"tt4", "Rosa's Garden", "2020-"}, {"bad/../id", "Odd", "2020"}, {"tt5", "Twins", "2001"}, {"tt6", "Twins", "2002"}, {"tt8", "Twins", ""}}
	for _, c := range []struct {
		title string
		year  int
		want  string
	}{
		{"The Harbour", 2024, "tt2"},
		{"The Harbour", 2025, "tt2"}, // festivals and cinemas differ by a year
		{"The Harbour", 2010, ""},
		{"Night Ferry Part 1", 2026, "tt3"},
		{"Night Ferry Part 1", 0, ""},
		{"Night Ferry Part 2", 2026, ""},
		{"Rosas Garden", 0, "tt4"},
		{"Night", 2026, ""},
		{"Odd", 2020, ""},
		{"Twins", 2002, "tt6"},
		{"Twins", 0, ""},
	} {
		if got := match(Query{Title: c.title, Year: c.year}, list); got != c.want {
			t.Errorf("%s (%d): got %q, not %q", c.title, c.year, got, c.want)
		}
	}
}

func TestRank(t *testing.T) {
	q := Query{File: "/m/The.Harbour.2024.1080p.WEBRip.x264-AAA.mkv", Language: "may", FPS: 23.976}
	got := rank(q, []candidate{
		{ID: "pal", Language: "msa", File: "The.Harbour.2024.1080p.WEBRip.x264-AAA.srt", FPS: 25000},
		{ID: "disc", Language: "may", File: "The.Harbour.2024.BluRay.srt", FPS: 23976},
		{ID: "same", Language: "may", File: "The.Harbour.2024.1080p.WEBRip.x264-AAA.srt", FPS: 23976},
		{ID: "half", Language: "may", File: "The.Harbour.2024.1080p.WEBRip.x264-AAA.CD1.srt"},
		{ID: "other", Language: "eng", File: "The.Harbour.2024.1080p.WEBRip.x264-AAA.srt"},
	})
	ids := []string{}
	for _, s := range got {
		ids = append(ids, s.ID)
	}
	if strings.Join(ids, " ") != "same disc" {
		t.Errorf("got %v", ids)
	}
}

func cues(to int) string {
	var b strings.Builder
	for s := 0; s < to; s += 20 {
		fmt.Fprintf(&b, "1 \r\n%02d:%02d:%02d,000 --> %02d:%02d:%02d,500\r\nLine %d\r\n\r\n", s/3600, s/60%60, s%60, s/3600, s/60%60, s%60+1, s)
	}
	return b.String()
}

func TestClean(t *testing.T) {
	b, ok := clean([]byte("\ufeff"+cues(600)+"2\r\n00:09:55,000 --> 00:09:58,000\r\nAdvertise your product here\r\n"), 620)
	if !ok || strings.Contains(string(b), "product") || strings.Count(string(b), "-->") != 30 || !strings.HasPrefix(string(b), "1\n00:00:00,000 --> 00:00:01,500\nLine 0\n\n2\n") {
		t.Errorf("%t %.200s", ok, b)
	}
	for _, d := range []float64{300, 900} {
		if _, ok := clean([]byte(cues(600)), d); ok {
			t.Errorf("ten minutes of subtitles are not for a movie of %v s", d)
		}
	}
	if _, ok := clean([]byte("<html>busy</html>"), 0); ok {
		t.Error("that is not a subtitle")
	}
}

func TestFind(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/catalog/series/top/search=My Show.json":
			json.NewEncoder(w).Encode(map[string]any{"metas": []title{{"tt7", "My Show", "2013-"}}})
		case "/subtitles/series/tt7:2:3.json":
			json.NewEncoder(w).Encode(map[string]any{"subtitles": []map[string]any{
				{"id": "1", "lang": "eng", "url": srv.URL + "/short"}, {"id": "2", "lang": "eng", "url": "http://elsewhere.example/x"},
				{"id": "3", "lang": "eng", "url": srv.URL + "/good"}, {"id": "4", "lang": "eng", "url": srv.URL + "/good"}}})
		case "/short":
			fmt.Fprint(w, cues(60))
		case "/good":
			fmt.Fprint(w, cues(600))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := &Client{titles: srv.URL, subs: srv.URL, http: srv.Client(), allowed: func(u *url.URL) bool { return "http://"+u.Host == srv.URL }}
	q := Query{Title: "My Show", Season: 2, Episode: 3, Language: "eng", Duration: 610}
	skip := map[string]bool{}
	for _, want := range []string{"3", "4"} {
		b, id, err := c.Find(context.Background(), q, skip)
		if err != nil || id != want || len(b) == 0 {
			t.Fatalf("got %q, %v", id, err)
		}
		skip[id] = true
	}
	if _, _, err := c.Find(context.Background(), q, skip); !errors.Is(err, ErrNone) {
		t.Errorf("got %v", err)
	}
	q.Episode = 4
	if _, _, err := c.Find(context.Background(), q, nil); err == nil || errors.Is(err, ErrNone) {
		t.Errorf("a service that fails is not the same as no subtitles: %v", err)
	}
}

func TestRepair(t *testing.T) {
	for in, want := range map[string]string{"â™ª la": "♪ la", "cafÃ©": "café", "â€œHiâ€\u009d": "“Hi”", "café": "café", "♪ ok": "♪ ok", "Привет": "Привет", "plain": "plain"} {
		if got := repair(in); got != want {
			t.Errorf("%q: got %q, not %q", in, got, want)
		}
	}
}

func TestCleanKeepsText(t *testing.T) {
	// Without numbers, a line that is a number belongs to the text.
	b, _ := clean([]byte("00:00:01,000 --> 00:00:02,000\nHow many?\n42\n\n00:00:03,000 --> 00:00:04,000\nSee www.example.com\nor ask\n"), 0)
	if want := "1\n00:00:01,000 --> 00:00:02,000\nHow many?\n42\n\n2\n00:00:03,000 --> 00:00:04,000\nor ask\n\n"; string(b) != want {
		t.Errorf("got %q", b)
	}
	// Numbered, but without empty lines, and one with no text at all.
	b, _ = clean([]byte("1\n00:00:01,000 --> 00:00:02,000\nYes\n2\n00:00:03,000 --> 00:00:04,000\n\n3\n00:00:05,000 --> 00:00:06,000\nNo"), 0)
	if want := "1\n00:00:01,000 --> 00:00:02,000\nYes\n\n2\n00:00:05,000 --> 00:00:06,000\nNo\n\n"; string(b) != want {
		t.Errorf("got %q", b)
	}
}

func TestHosts(t *testing.T) {
	for u, want := range map[string]bool{"https://subs5.strem.io/x": true, "http://subs5.strem.io/x": false, "https://subs5.strem.io:8443/x": false, "https://other.strem.io/x": false, "https://subs5.strem.io.example/x": false} {
		if p, _ := url.Parse(u); New().allowed(p) != want {
			t.Errorf("%s: %t", u, !want)
		}
	}
}

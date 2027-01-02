package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/huseinzol05/homeflix/media"
)

func TestFoundSubtitles(t *testing.T) {
	a := &App{dir: t.TempDir()}
	os.MkdirAll(a.foundDir(), 0o700)
	m := &media.Movie{ID: "aa", Modified: 7, Subs: []media.Subtitle{{Label: "French", Language: "fre", Stream: 3}}}
	add := func(lang string) {
		os.WriteFile(filepath.Join(a.foundDir(), foundName(m, lang)), nil, 0o600)
		a.addFound(m)
	}
	add("may")
	malay := track(m.Subs[1])
	if m.Subs[1].Label != "Malay (found online)" || lacks(m, "may") || lacks(m, "fra") || !lacks(m, "eng") {
		t.Errorf("got %+v", m.Subs)
	}
	add("eng") // comes before the other one
	if len(m.Subs) != 3 || subIndex(m, malay) != 2 || subIndex(m, "#3") != 0 || subIndex(m, "") != -1 {
		t.Errorf("got %+v", m.Subs)
	}
	if other := (&media.Movie{ID: "aa", Modified: 8}); lacks(m, "eng") || !lacks(other, "eng") {
		t.Error("subtitles belong to one version of a file")
	}
	if lacks(&media.Movie{Subs: []media.Subtitle{{Label: "Subtitle file", Path: "/m/a.srt"}}}, "eng") {
		t.Error("a file without a language counts")
	}
}

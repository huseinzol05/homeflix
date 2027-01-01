package app

import "testing"

func TestWantFile(t *testing.T) {
	for name, want := range map[string]bool{
		"Show/Show.S01E01.mkv": true, "Show/Subs/English.SRT": true, "Film.MP4": true,
		"Film/sample.mkv": false, "Film/film-sample.mkv": false, "Sampler.2020.mkv": true,
		"Film/readme.txt": false, "Film/setup.exe": false, "Film/poster.jpg": false,
	} {
		if wantFile(name) != want {
			t.Errorf("wantFile(%q) is not %v", name, want)
		}
	}
}

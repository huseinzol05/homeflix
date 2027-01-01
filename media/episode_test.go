package media

import "testing"

func TestParseEpisode(t *testing.T) {
	for path, want := range map[string]Episode{
		"/m/Example.Show.S01E02.The.Big.Race.1080p.WEB-DL.x264.mkv": {"Example Show", 1, 2, 0, "The Big Race"},
		"/m/Example Show (2013) - S02E05-E06 - Two Parts.mkv":       {"Example Show", 2, 5, 6, "Two Parts"},
		"/m/example_show_s10e110.mkv":                               {"example show", 10, 110, 0, ""},
		"/m/Example Show 3x07 Title [720p].mkv":                     {"Example Show", 3, 7, 0, "Title"},
		"/m/Example Show/Season 04/07 - Title.mkv":                  {"Example Show", 4, 7, 0, "Title"},
		"/m/Example.Show.Season.1.1080p/Episode 3.mp4":              {"Example Show", 1, 3, 0, ""},
		"/m/Example Show/Season 2/S02E09.mkv":                       {"Example Show", 2, 9, 0, ""},
		"/m/Example Show/Specials/01 Holiday.mkv":                   {"Example Show", 0, 1, 0, "Holiday"},
		"/m/Example Show Season 5 Episode 12.mkv":                   {"Example Show", 5, 12, 0, ""},
		"drive:Example Show/S01/01.mkv":                             {"Example Show", 1, 1, 0, ""},
		"drive:Example.Show.S03E04.mkv":                             {"Example Show", 3, 4, 0, ""},
		"/m/Example Show S01E01 1080p.mkv":                          {"Example Show", 1, 1, 0, ""},
	} {
		if got := ParseEpisode(path); got == nil || *got != want {
			t.Errorf("%s: got %+v", path, got)
		}
	}
	for _, path := range []string{"/m/Example.Movie.2024.1080p.mkv", "/m/Movie 1920x1080.mkv", "/m/12 Example Men.mkv", "/m/Ocean's 11 (2001).mkv", "/m/2001.A.Space.Story.1968.mkv", "drive:1917.mkv"} {
		if got := ParseEpisode(path); got != nil {
			t.Errorf("%s is a movie: got %+v", path, got)
		}
	}
	if title, _ := ParseName("drive:1917.mkv"); title != "1917" {
		t.Errorf("got %q", title)
	}
	a, b := Episode{Show: "PAW Patrol"}, Episode{Show: "Paw-Patrol"}
	if a.ShowKey() != b.ShowKey() {
		t.Error("spellings must match")
	}
}

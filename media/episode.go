package media

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// MinEpisode is the smallest file shown when its name says it is an episode.
const MinEpisode = 15 << 20

// Episode is a movie's place in a show.
type Episode struct {
	Show   string `json:"show"`
	Season int    `json:"season"` // 0 for specials
	Number int    `json:"number"`
	Last   int    `json:"last"` // above Number when one file holds several
	Title  string `json:"title"`
}

var (
	codeRE    = regexp.MustCompile(`(?i)\bs(\d{1,2})\s*-?\s*e(\d{1,3})(?:\s*-?\s*e(\d{1,3})|-(\d{1,3}))?\b`)
	crossRE   = regexp.MustCompile(`(?i)\b(\d{1,2})x(\d{2,3})(?:-(?:\d{1,2}x)?(\d{2,3}))?\b`)
	wordsRE   = regexp.MustCompile(`(?i)\bseason\s*(\d{1,2})\b.*?\b(?:episode|ep)\s*(\d{1,3})\b`)
	seasonRE  = regexp.MustCompile(`(?i)\b(?:season|series|s)\s*(\d{1,2})\b`)
	specialRE = regexp.MustCompile(`(?i)^specials?$`)
	numberRE  = regexp.MustCompile(`(?i)^(?:episode|ep|e)?\s*(\d{1,3})\b|\b(?:episode|ep)\s*(\d{1,3})\b`)
)

// ParseEpisode reads names such as "Show.S01E02.Title.1080p.mkv", "Show 1x02.mkv"
// and "Show/Season 1/02 - Title.mkv". It returns nil for a movie.
func ParseEpisode(path string) *Episode {
	path = strings.TrimPrefix(path, "drive:")
	dirs := strings.Split(filepath.Dir(path), "/")
	base := spaced(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
	num := func(s string) int { n, _ := strconv.Atoi(s); return n }
	group := func(m []int, i int) string {
		if m[2*i] < 0 {
			return ""
		}
		return base[m[2*i]:m[2*i+1]]
	}
	e := &Episode{}
	before, after := "", ""
	if m := codeRE.FindStringSubmatchIndex(base); m != nil {
		e.Season, e.Number, e.Last = num(group(m, 1)), num(group(m, 2)), num(group(m, 3)+group(m, 4))
		before, after = base[:m[0]], base[m[1]:]
	} else if m := crossRE.FindStringSubmatchIndex(base); m != nil {
		e.Season, e.Number, e.Last = num(group(m, 1)), num(group(m, 2)), num(group(m, 3))
		before, after = base[:m[0]], base[m[1]:]
	} else if m := wordsRE.FindStringSubmatchIndex(base); m != nil {
		e.Season, e.Number = num(group(m, 1)), num(group(m, 2))
		before, after = base[:m[0]], base[m[1]:]
	} else {
		// Without a code in the name, the folder must say which season it is.
		folder := spaced(dirs[len(dirs)-1])
		s := seasonRE.FindStringSubmatch(folder)
		m := numberRE.FindStringSubmatchIndex(base)
		if s == nil && !specialRE.MatchString(folder) || m == nil {
			return nil
		}
		if s != nil {
			e.Season = num(s[1])
		}
		e.Number = num(group(m, 1) + group(m, 2))
		before, after = base[:m[0]], base[m[1]:]
	}
	if e.Last <= e.Number {
		e.Last = 0
	}
	e.Show = tidy(before)
	for i := len(dirs) - 1; i >= 0 && e.Show == ""; i-- {
		d := spaced(dirs[i])
		if specialRE.MatchString(d) {
			continue
		}
		if m := seasonRE.FindStringIndex(d); m != nil {
			d = d[:m[0]]
		}
		e.Show = tidy(d)
	}
	if e.Show == "" {
		return nil
	}
	e.Title = tidy(after)
	return e
}

func spaced(s string) string { return strings.TrimSpace(splitRE.ReplaceAllString(s, " ")) }

// tidy cuts a name at the year or the format words.
func tidy(s string) string {
	words := strings.Fields(strings.Trim(s, " -–"))
	for i, w := range words {
		if junkRE.MatchString(strings.Trim(w, "-")) || i > 0 && i == len(words)-1 && yearRE.MatchString(w) {
			words = words[:i]
			break
		}
	}
	return strings.Trim(strings.Join(words, " "), " -–")
}

// Wanted reports whether a file is big enough to be a movie or an episode.
func Wanted(path string, size int64) bool {
	return size >= MinSize || size >= MinEpisode && ParseEpisode(path) != nil
}

// SetName works out the title, year and episode from the path.
func (m *Movie) SetName() {
	m.Title, m.Year = ParseName(m.Path)
	m.Episode = ParseEpisode(m.Path)
	if e := m.Episode; e != nil {
		m.Title = e.Show + " S" + strconv.Itoa(e.Season) + ":E" + strconv.Itoa(e.Number)
		if e.Title != "" {
			m.Title += " " + e.Title
		}
	}
}

// ShowKey is the same for every spelling of a show's name.
func (e *Episode) ShowKey() string {
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(" -.,:!?'’&", r) {
			return -1
		}
		return r
	}, strings.ToLower(e.Show))
}

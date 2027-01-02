// Package subsearch finds subtitles on the internet. It looks up a title at
// Cinemeta, and asks the OpenSubtitles add-on of Stremio for what there is.
// Neither needs an account.
package subsearch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
)

// Query is what is known about a movie or an episode.
type Query struct {
	Title    string // of the movie or the show
	Year     int    // 0 when not known
	Season   int
	Episode  int    // 0 for a movie
	File     string // the name often tells which release it is
	Language string // three letters, such as eng
	FPS      float64
	Duration float64 // in seconds
}

// ErrNone means that the services answered, but have nothing that fits.
var ErrNone = errors.New("no subtitles were found for this one")

// Client asks the services. The zero value is not useful; see New.
type Client struct {
	titles, subs string
	allowed      func(*url.URL) bool // where subtitles may come from
	http         *http.Client
}

// New returns a client for the public services.
func New() *Client {
	c := &Client{titles: "https://v3-cinemeta.strem.io", subs: "https://opensubtitles-v3.strem.io"}
	c.allowed = func(u *url.URL) bool { return u.Scheme == "https" && hostRE.MatchString(u.Host) }
	c.http = &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) > 3 || !c.allowed(r.URL) {
			return errors.New("sent to an unexpected address")
		}
		return nil
	}}
	return c
}

// Find returns the subtitle that fits best, as SRT, and its ID. Those in skip
// are left out, to get another one.
func (c *Client) Find(ctx context.Context, q Query, skip map[string]bool) (srt []byte, id string, err error) {
	imdb, err := c.title(ctx, q)
	if err != nil {
		return nil, "", err
	}
	path := "/subtitles/movie/" + imdb + ".json"
	if q.Episode > 0 {
		path = fmt.Sprintf("/subtitles/series/%s:%d:%d.json", imdb, q.Season, q.Episode)
	}
	var found struct {
		Subtitles []candidate `json:"subtitles"`
	}
	if err := c.json(ctx, c.subs+path, &found); err != nil {
		return nil, "", err
	}
	list := rank(q, found.Subtitles)
	tries := 0
	for _, s := range list {
		if skip[s.ID] {
			continue
		}
		if tries++; tries > 5 {
			break
		}
		u, e := url.Parse(s.URL)
		if e != nil || !c.allowed(u) {
			continue
		}
		b, e := c.get(ctx, s.URL, 2<<20)
		if e != nil {
			err = e
			continue
		}
		if srt, ok := clean(b, q.Duration); ok {
			return srt, s.ID, nil
		}
	}
	if err != nil {
		return nil, "", err
	}
	return nil, "", ErrNone
}

func (c *Client) get(ctx context.Context, url string, most int64) ([]byte, error) {
	r, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	r.Header.Set("User-Agent", "homeflix")
	resp, err := c.http.Do(r)
	if err != nil {
		return nil, fmt.Errorf("the subtitle service did not answer: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("the subtitle service answered %s", resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, most+1))
	if err == nil && int64(len(b)) > most {
		err = errors.New("the subtitle service sent too much")
	}
	return b, err
}

func (c *Client) json(ctx context.Context, url string, v any) error {
	b, err := c.get(ctx, url, 8<<20)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("the subtitle service sent something unexpected: %w", err)
	}
	return nil
}

type title struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Year string `json:"releaseInfo"` // 2024, or 2013-2020 for a show
}

// hostRE are the hosts of Stremio that send titles and subtitles.
var hostRE = regexp.MustCompile(`^(v3-cinemeta|opensubtitles-v3|subs\d*)\.strem\.io(:443)?$`)

var imdbRE = regexp.MustCompile(`^tt\d+$`)

// title finds the IMDb number.
func (c *Client) title(ctx context.Context, q Query) (string, error) {
	kind := "movie"
	if q.Episode > 0 {
		kind = "series"
	}
	var found struct {
		Metas []title `json:"metas"`
	}
	if err := c.json(ctx, c.titles+"/catalog/"+kind+"/top/search="+url.PathEscape(q.Title)+".json", &found); err != nil {
		return "", err
	}
	if id := match(q, found.Metas); id != "" {
		return id, nil
	}
	return "", ErrNone
}

// match picks the title that is meant, and none rather than a doubtful one:
// subtitles of another movie are worse than no subtitles.
func match(q Query, list []title) string {
	want := plain(q.Title)
	best, id, equals := 0, "", 0
	for _, t := range list {
		name, year := plain(t.Name), 0
		if len(t.Year) >= 4 {
			year, _ = strconv.Atoi(t.Year[:4])
		}
		if want == "" || !imdbRE.MatchString(t.ID) {
			continue
		}
		apart, fit := max(year-q.Year, q.Year-year), 0
		switch {
		case name == want && q.Year > 0 && apart == 0:
			fit = 4
		case name != want && q.Year > 0 && apart == 0 && (begins(name, want) || begins(want, name)):
			fit = 3 // file names leave out the end of long titles, or add to them
		case name == want && q.Year > 0 && year > 0 && apart == 1:
			fit = 2 // festivals and cinemas
		case name == want && (q.Year == 0 || year == 0):
			fit = 1
		}
		if fit > best {
			best, id, equals = fit, t.ID, 1
		} else if fit == best && fit > 0 {
			equals++
		}
	}
	// Two movies with one name cannot be told apart. Of shows the first is the
	// known one, and their files seldom have a year.
	if equals > 1 && q.Episode == 0 {
		return ""
	}
	return id
}

// begins reports whether a title of two words or more is the start of another.
func begins(long, short string) bool {
	return strings.Contains(short, " ") && strings.HasPrefix(long, short+" ")
}

// plain leaves the words of a title: "Rocky's Day: Part 1" is "rockys day part 1".
func plain(s string) string {
	s = strings.NewReplacer("'", "", "’", "", "&", " and ").Replace(strings.ToLower(s))
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }), " ")
}

type candidate struct {
	ID       string  `json:"id"`
	URL      string  `json:"url"`
	Language string  `json:"lang"`
	File     string  `json:"subtitleFileName"`
	Release  string  `json:"movieReleaseName"`
	FPS      float64 `json:"fpsMilli"`
}

// Some languages have two codes.
var codes = map[string]string{"may": "msa", "chi": "zho", "fre": "fra", "ger": "deu", "dut": "nld", "gre": "ell", "cze": "ces", "rum": "ron", "ice": "isl"}

func code(c string) string {
	if other := codes[c]; other != "" {
		return other
	}
	return c
}

// rank sorts the subtitles in the wanted language, best first. One that was made
// for the same release has the same timing, so what the names share counts most.
func rank(q Query, all []candidate) []candidate {
	words := map[string]bool{}
	for _, w := range strings.Fields(plain(strings.TrimSuffix(filepath.Base(q.File), filepath.Ext(q.File)))) {
		words[w] = true
	}
	list, score := []candidate{}, map[string]float64{}
	for _, s := range all {
		if s.ID == "" || s.Language == "" || code(s.Language) != code(q.Language) {
			continue
		}
		if s.FPS > 0 && q.FPS > 0 && math.Abs(s.FPS/1000-q.FPS) > 0.1 {
			continue // it would drift away from the picture
		}
		seen, n, part := map[string]bool{}, 0.0, false
		for _, w := range strings.Fields(plain(s.File + " " + s.Release)) {
			if seen[w] {
				continue
			}
			seen[w] = true
			switch {
			case w == "cd1" || w == "cd2" || w == "forced":
				part = true
			case w == "hi" || w == "sdh" || w == "cc": // also describes sounds
				n -= 0.5
			case words[w]:
				n++
			}
		}
		if part {
			continue
		}
		if s.FPS > 0 && q.FPS > 0 {
			n += 2
		}
		if _, twice := score[s.ID]; !twice {
			list = append(list, s)
		}
		score[s.ID] = n
	}
	sort.SliceStable(list, func(i, j int) bool { return score[list[i].ID] > score[list[j].ID] })
	return list
}

var (
	timeRE = regexp.MustCompile(`(\d{1,2}):(\d\d):(\d\d)[,.](\d{3})\s*-->\s*(\d{1,2}):(\d\d):(\d\d)[,.](\d{3})`)
	// numberRE is a number on a line of its own at the end, with the empty line before it, if any.
	numberRE = regexp.MustCompile(`(\n[ \t]*)?\n[ \t]*(\d+)[ \t]*\n?$`)
	adRE     = regexp.MustCompile(`(?i)opensubtitles|osdb\.link|advertise your product|www\.[a-z0-9-]+\.[a-z]{2,}`)
)

// repair undoes what some files went through: UTF-8 that was taken for
// Windows-1252 and encoded again, which turns é into Ã©.
func repair(s string) string {
	b, twice := []byte{}, false
	for _, r := range s {
		c, ok := charmap.Windows1252.EncodeRune(r)
		if !ok {
			if r > 0xff {
				return s
			}
			c = byte(r)
		}
		b, twice = append(b, c), twice || c >= 0x80
	}
	if !twice || !utf8.Valid(b) {
		return s
	}
	return string(b)
}

// clean leaves out the advertisements and reports whether the subtitles run to
// about the end of a movie of that length, which those of another cut do not.
func clean(b []byte, duration float64) ([]byte, bool) {
	text := strings.ReplaceAll(strings.TrimPrefix(string(b), "\ufeff"), "\r\n", "\n")
	var out strings.Builder
	n, last := 0, 0.0
	at := timeRE.FindAllStringSubmatchIndex(text, -1)
	for i, m := range at {
		end := len(text)
		if i+1 < len(at) {
			end = at[i+1][0]
		}
		words := text[m[1]:end]
		if i+1 < len(at) { // the number of the next one is at the end
			if n := numberRE.FindStringSubmatchIndex(words); n != nil && (n[2] != n[3] || words[n[4]:n[5]] == strconv.Itoa(i+2)) {
				words = words[:n[0]]
			}
		}
		lines := []string{}
		for _, l := range strings.Split(words, "\n") {
			if l = strings.TrimSpace(l); l != "" && !adRE.MatchString(l) { // an empty line would end the text there
				lines = append(lines, l)
			}
		}
		if words = strings.Join(lines, "\n"); words == "" {
			continue
		}
		words = repair(words)
		part := func(k int) float64 { v, _ := strconv.Atoi(text[m[2*k]:m[2*k+1]]); return float64(v) }
		last = max(last, part(5)*3600+part(6)*60+part(7))
		n++
		fmt.Fprintf(&out, "%d\n%02.0f:%02.0f:%02.0f,%s --> %02.0f:%02.0f:%02.0f,%s\n%s\n\n", n, part(1), part(2), part(3), text[m[8]:m[9]], part(5), part(6), part(7), text[m[16]:m[17]], words)
	}
	fits := duration <= 0 || last > duration*0.75 && last < duration+30 && float64(n) > duration/60
	return []byte(out.String()), n > 0 && fits
}

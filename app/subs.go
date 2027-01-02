package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/huseinzol05/homeflix/media"
	"github.com/huseinzol05/homeflix/subsearch"
)

var langRE = regexp.MustCompile(`^[a-z]{3}$`)

func (s *settings) subLang() string {
	if s.SubLang == "" {
		return "eng"
	}
	return s.SubLang
}

func (a *App) foundDir() string { return filepath.Join(a.dir, "subtitles") }

// foundName is where the subtitles for m from the internet belong. They are not
// put next to the movie, which may be in a folder that is shared or synced.
func foundName(m *media.Movie, lang string) string {
	return fmt.Sprintf("%s-%d.%s.srt", m.ID, m.Modified, lang)
}

// addFound adds the subtitles that were found before. m must not be in the
// library yet, as others read it there.
func (a *App) addFound(m *media.Movie) {
	paths, _ := filepath.Glob(filepath.Join(a.foundDir(), foundName(m, "*")))
	subs := []media.Subtitle{}
	for _, s := range m.Subs {
		if filepath.Dir(s.Path) != a.foundDir() {
			subs = append(subs, s)
		}
	}
	for _, p := range paths {
		if st, err := os.Stat(p); err == nil {
			lang := strings.TrimPrefix(filepath.Ext(strings.TrimSuffix(p, ".srt")), ".")
			subs = append(subs, media.Subtitle{Label: media.LanguageName(lang) + " (found online)", Language: lang, Path: p, Modified: st.ModTime().Unix()})
		}
	}
	m.Subs = subs
}

// findSub gets subtitles for a movie from the internet. Asked again, it gets
// others. With missing it does nothing when that is no longer wanted.
func (a *App) findSub(ctx context.Context, id, lang string, missing bool) error {
	a.subOp.Lock()
	defer a.subOp.Unlock()
	m := a.movie(id)
	if missing {
		a.mu.Lock()
		on := a.set.FindSubs && a.set.subLang() == lang
		a.mu.Unlock()
		if m == nil || !on || !lacks(m, lang) {
			return nil
		}
	}
	if m == nil {
		return errors.New("that movie is gone")
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	q := subsearch.Query{Title: m.Title, Year: m.Year, File: m.Path, Language: lang, FPS: m.FPS, Duration: m.Duration}
	if e := m.Episode; e != nil {
		q.Title, q.Season, q.Episode = e.Show, e.Season, e.Number
	}
	name := foundName(m, lang)
	had := a.subHad[name]
	if had == nil {
		had = map[string]bool{}
		a.subHad[name] = had
	}
	b, got, err := a.subs.Find(ctx, q, had)
	if errors.Is(err, subsearch.ErrNone) && len(had) > 0 {
		clear(had) // begin again with the best one the next time
		return errors.New("there are no others for this one")
	}
	if err != nil {
		return err
	}
	if err := os.MkdirAll(a.foundDir(), 0o700); err != nil {
		return err
	}
	path := filepath.Join(a.foundDir(), name)
	if err := os.WriteFile(path+".tmp", b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return err
	}
	had[got] = true
	a.update(func(s *settings) { delete(s.SubMS, subKey(m, path)) }) // that was for the last one
	log.Printf("found %s subtitles for %q", media.LanguageName(lang), m.Title)
	a.mu.Lock()
	defer a.mu.Unlock()
	list := a.all()
	for i, old := range list {
		if old.ID == m.ID {
			fresh := *old
			a.addFound(&fresh)
			list[i] = &fresh
		}
	}
	a.movies = list
	return nil
}

// track names a subtitle. Its place in the list changes when others are found.
func track(s media.Subtitle) string {
	if s.Path != "" {
		return s.Path
	}
	return fmt.Sprint("#", s.Stream)
}

// subKey names a subtitle of a movie in the settings.
func subKey(m *media.Movie, track string) string { return m.ID + " " + track }

// subMS is how much later than its file says a subtitle is shown.
func (a *App) subMS(m *media.Movie, track string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.set.SubMS[subKey(m, track)]
}

func (s *settings) subSize() int {
	if s.SubSize == 0 {
		return 100
	}
	return s.SubSize
}

func (a *App) subSize() int { a.mu.Lock(); defer a.mu.Unlock(); return a.set.subSize() }

// subIndex is the place of a track in the subtitles of m, or -1.
func subIndex(m *media.Movie, name string) int {
	for i, s := range m.Subs {
		if track(s) == name {
			return i
		}
	}
	return -1
}

// lacks reports whether m has no subtitles in a language. Files that do not say
// their language count as the right one.
func lacks(m *media.Movie, lang string) bool {
	name := media.LanguageName(lang)
	for _, s := range m.Subs {
		if s.Path != "" && s.Label == "Subtitle file" || s.Language != "" && media.LanguageName(s.Language) == name || strings.HasPrefix(s.Label, name) {
			return false
		}
	}
	return true
}

// subsLoop finds missing subtitles by itself, when that is switched on.
func (a *App) subsLoop() {
	again := map[string]time.Time{}
	for ; ; time.Sleep(20 * time.Second) {
		a.mu.Lock()
		on, movies := a.set.FindSubs, a.movies
		a.mu.Unlock()
		if !on {
			continue
		}
		for _, m := range movies {
			a.mu.Lock()
			on, lang := a.set.FindSubs, a.set.subLang()
			a.mu.Unlock()
			key := foundName(m, lang)
			if !on || !lacks(m, lang) || time.Now().Before(again[key]) {
				continue
			}
			again[key] = time.Now().Add(24 * time.Hour) // new movies get theirs later
			if err := a.findSub(context.Background(), m.ID, lang, true); err != nil && !errors.Is(err, subsearch.ErrNone) {
				log.Printf("looking for subtitles for %q: %v", m.Title, err)
				again[key] = time.Now().Add(time.Hour)
			}
			time.Sleep(2 * time.Second)
		}
	}
}

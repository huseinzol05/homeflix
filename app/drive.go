package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"homeflix/gdrive"
	"homeflix/media"
)

// Drive movies are kept in a file, so that they show at once after a restart
// and are not read over the internet again.
func (a *App) driveListPath() string { return filepath.Join(a.cache, "drive.json") }

func (a *App) loadDriveList() {
	b, err := os.ReadFile(a.driveListPath())
	if err != nil || !a.drive.Connected() {
		return
	}
	list := []*media.Movie{}
	if err := json.Unmarshal(b, &list); err != nil {
		log.Print(err)
		return
	}
	for _, m := range list {
		m.URL = a.drive.URL
		m.SetName() // an older version may have read it differently
	}
	a.remote = list
}

// scanDrive lists the movies in Drive and reads the details of new ones.
func (a *App) scanDrive(ctx context.Context) error {
	if !a.drive.Connected() {
		a.mu.Lock()
		a.remote = nil
		a.mu.Unlock()
		return nil
	}
	account := a.drive.Account()
	if err := a.drive.Start(ctx); err != nil {
		return err
	}
	files, err := a.drive.List(ctx, media.Extensions())
	if err != nil {
		return err
	}
	names, videos := map[string]int64{}, []gdrive.File{}
	for _, f := range files {
		switch {
		case !media.IsVideo(f.Path):
			names[f.Path] = f.Modified.Unix()
		case media.Wanted(f.Path, f.Size):
			videos = append(videos, f)
		}
	}
	a.mu.Lock()
	known := map[string]*media.Movie{}
	for _, m := range a.remote {
		known[m.Path] = m
	}
	a.mu.Unlock()
	found := make([]*media.Movie, len(videos))
	var wg sync.WaitGroup
	gate := make(chan struct{}, 4)
	var failed atomic.Int32
	tried := []string{}
	for i, f := range videos {
		if m := known[f.Path]; m != nil && m.Size == f.Size && m.Modified == f.Modified.Unix() {
			fresh := *m // others may be reading the old one
			fresh.SetSidecars(names)
			found[i] = &fresh
			continue
		}
		key := fmt.Sprint(f.Path, f.Modified.Unix())
		if a.driveFails[key] >= 3 { // broken, not just a bad moment
			continue
		}
		a.driveFails[key]++
		tried = append(tried, key)
		wg.Add(1)
		go func() {
			defer wg.Done()
			gate <- struct{}{}
			defer func() { <-gate }()
			m, err := media.ProbeRemote(ctx, f.Path, f.Size, f.Modified.Unix(), names, a.drive.URL)
			if err != nil {
				log.Print(err)
				failed.Add(1)
				return
			}
			found[i] = m
		}()
	}
	wg.Wait()
	if failed.Load() == 0 {
		for _, k := range tried {
			delete(a.driveFails, k)
		}
	}
	list := []*media.Movie{}
	for _, m := range found {
		if m != nil {
			list = append(list, m)
		}
	}
	a.mu.Lock()
	if a.drive.Account() != account { // signed out meanwhile
		a.mu.Unlock()
		return nil
	}
	a.remote = list
	a.mu.Unlock()
	b, err := json.Marshal(list)
	if err != nil {
		return err
	}
	tmp := a.driveListPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, a.driveListPath()); err != nil {
		return err
	}
	if n := failed.Load(); n > 0 {
		return fmt.Errorf("%d movies could not be read; trying again soon", n)
	}
	return nil
}

// signOut forgets the account and its movies. A movie from Drive must be stopped
// first.
func (a *App) signOut() error {
	return a.player.do("", func(context.Context) error {
		a.player.mu.Lock()
		x := a.player.sess
		a.player.mu.Unlock()
		if x != nil && x.movie.Remote {
			return errors.New("stop the movie first")
		}
		if err := a.drive.SignOut(); err != nil {
			return err
		}
		a.mu.Lock()
		a.remote = nil
		a.mu.Unlock()
		if err := os.Remove(a.driveListPath()); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	})
}

// fetchSubs reads the subtitles inside a Drive movie in the background. That
// takes minutes, because they are spread over the whole file.
func (a *App) fetchSubs(m *media.Movie) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fetching[m.ID] {
		return
	}
	a.fetching[m.ID] = true
	go func() {
		err := media.WarmVTT(context.Background(), m, a.cache)
		if err != nil {
			log.Print(err)
		}
		a.mu.Lock()
		delete(a.fetching, m.ID)
		a.mu.Unlock()
		a.player.mu.Lock()
		if x := a.player.sess; x != nil && x.movie.ID == m.ID {
			a.player.note = "The subtitles are ready. Choose them in the player."
			if err != nil {
				a.player.note = "The subtitles of this movie could not be read."
			}
		}
		a.player.mu.Unlock()
	}()
}

// passOn sends a file from Drive to the TV as it is.
func passOn(w http.ResponseWriter, r *http.Request, url string) {
	req, err := http.NewRequestWithContext(r.Context(), r.Method, url, nil)
	if err != nil {
		http.Error(w, "bad address", 500)
		return
	}
	if rg := r.Header.Get("Range"); rg != "" {
		req.Header.Set("Range", rg)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		http.Error(w, "Google Drive does not answer", 502)
		return
	}
	defer resp.Body.Close()
	for _, h := range []string{"Content-Length", "Content-Range", "Accept-Ranges"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

const driveEvery = 30 * time.Minute

package app

import (
	"context"
	"log"

	"github.com/huseinzol05/homeflix/media"
)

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

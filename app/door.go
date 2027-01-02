package app

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

//go:embed web/enter.html
var enterPage []byte

// lock is the PIN for other devices. Who typed it gets a cookie with Pass. A new
// PIN comes with a new Pass, so that everybody has to type it again.
type lock struct {
	Salt string `json:"salt"`
	Hash string `json:"hash"`
	Pass string `json:"pass"`
}

// door counts wrong PINs, over all devices: somebody who guesses can have many
// addresses.
type door struct {
	mu    sync.Mutex
	wrong int
	until time.Time
}

const (
	passCookie = "homeflix"
	freeTries  = 5
)

var pinRE = regexp.MustCompile(`^[0-9]{4,12}$`)

func newLock(pin string) *lock {
	l := &lock{Salt: rand.Text(), Pass: rand.Text() + rand.Text()}
	l.Hash = l.hash(pin)
	return l
}

func (l *lock) hash(pin string) string {
	b, err := pbkdf2.Key(sha256.New, pin, []byte(l.Salt), 200_000, 32)
	if err != nil {
		panic(err) // only for impossible lengths
	}
	return hex.EncodeToString(b)
}

func same(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func (a *App) pin() *lock { a.mu.Lock(); defer a.mu.Unlock(); return a.set.PIN }

// setPIN changes the PIN for other devices, or with "" lets them in without one.
func (a *App) setPIN(pin string) error {
	var l *lock
	if pin != "" {
		if !pinRE.MatchString(pin) {
			return errors.New("a PIN has 4 to 12 digits")
		}
		l = newLock(pin)
	}
	old := a.pin()
	if err := a.update(func(s *settings) { s.PIN = l }); err != nil {
		a.update(func(s *settings) { s.PIN = old })
		return fmt.Errorf("the PIN could not be saved: %w", err)
	}
	a.door.mu.Lock()
	a.door.wrong, a.door.until = 0, time.Time{}
	a.door.mu.Unlock()
	return nil
}

// enter checks a PIN. After some wrong ones everybody has to wait, longer each
// time, up to an hour.
func (a *App) enter(pin string) (*lock, error) {
	a.door.mu.Lock()
	defer a.door.mu.Unlock()
	l := a.pin()
	if l == nil {
		return nil, nil
	}
	if wait := time.Until(a.door.until); wait > 0 {
		return nil, fmt.Errorf("too many wrong PINs. Try again in %.0f min, or set a new PIN on the Mac", math.Ceil(wait.Minutes()))
	}
	if pinRE.MatchString(pin) && same(l.hash(pin), l.Hash) {
		a.door.wrong = 0
		return l, nil
	}
	if a.door.wrong++; a.door.wrong >= freeTries {
		a.door.until = time.Now().Add(min(time.Minute<<min(a.door.wrong-freeTries, 6), time.Hour))
	}
	return nil, errors.New("that is not the PIN")
}

// locked lets other devices in only after they gave the PIN, when there is one.
func (a *App) locked(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path == "/api/enter" {
			var in struct {
				Pin string `json:"pin"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&in); err != nil {
				http.Error(w, "bad request", 400)
				return
			}
			l, err := a.enter(strings.TrimSpace(in.Pin))
			if err != nil {
				log.Printf("no entry for %s: %v", address(r.RemoteAddr), err)
			} else if l != nil {
				http.SetCookie(w, &http.Cookie{Name: passCookie, Value: l.Pass, Path: "/", MaxAge: 365 * 24 * 3600, HttpOnly: true, SameSite: http.SameSiteStrictMode})
			}
			reply(w, map[string]bool{"ok": true}, err)
			return
		}
		l := a.pin()
		if l == nil || onThisMac(r) {
			h.ServeHTTP(w, r)
			return
		}
		if c, err := r.Cookie(passCookie); err == nil && same(c.Value, l.Pass) {
			h.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Path == "/" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; frame-ancestors 'none'")
			w.WriteHeader(http.StatusUnauthorized)
			w.Write(enterPage)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":"type the PIN first"}`))
	})
}

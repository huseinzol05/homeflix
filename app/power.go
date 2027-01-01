package app

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/huseinzol05/homeflix/cast"
	"github.com/huseinzol05/homeflix/philips"
)

// Switching a TV off is not part of Cast. Philips TVs have a service for it,
// which wants to be paired once with a PIN from the screen.

func (a *App) powerPath() string { return filepath.Join(a.dir, "philips.json") }

// powerID is what the keys of a TV are kept under.
func powerID(d cast.Device) string {
	if d.ID != "" {
		return d.ID
	}
	return d.Name
}

func (a *App) powerKeys(d cast.Device) *philips.Keys {
	all := map[string]*philips.Keys{}
	if b, err := os.ReadFile(a.powerPath()); err == nil {
		json.Unmarshal(b, &all)
	}
	return all[powerID(d)]
}

func (a *App) savePowerKeys(d cast.Device, k *philips.Keys) error {
	all := map[string]*philips.Keys{}
	if b, err := os.ReadFile(a.powerPath()); err == nil {
		json.Unmarshal(b, &all)
	}
	all[powerID(d)] = k
	b, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	tmp := a.powerPath() + ".new"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, a.powerPath())
}

// power switches the TV off when it is on, and on when it is off. It reports
// whether the TV has to be paired first; then it shows a PIN.
func (p *player) power() (pair bool, err error) {
	err = p.do("Asking the TV", func(ctx context.Context) error {
		c, err := p.connect(ctx, false)
		if err != nil { // off
			_, err := p.connect(ctx, true)
			return err
		}
		tv := p.app.tv()
		host, _, err := net.SplitHostPort(tv.Addr)
		if err != nil {
			return err
		}
		keys := p.app.powerKeys(tv)
		if keys == nil {
			if !philips.Supported(ctx, host) {
				return errors.New("only Philips Android TVs can be switched off from here")
			}
			x, err := philips.Pair(ctx, host)
			if err != nil {
				return stuck(err)
			}
			p.mu.Lock()
			p.pairing, p.pairTV = x, tv
			p.mu.Unlock()
			pair = true
			return nil
		}
		was := c.Status().Standby
		p.save()
		switch err = philips.Power(ctx, host, keys); {
		case errors.Is(err, philips.ErrChanged):
			p.app.findTV(ctx)
			return err
		case errors.Is(err, philips.ErrRefused):
			if err := p.app.savePowerKeys(tv, nil); err != nil {
				return err
			}
			return errors.New("the TV has forgotten this computer. Press the button again to pair it")
		case err != nil:
			return stuck(err)
		}
		if !was {
			p.mu.Lock()
			p.sess = nil // or the watcher would start it again
			p.mu.Unlock()
		}
		return switched(ctx, c, was)
	})
	return pair, err
}

// switched waits until the TV is no longer how it was. One that is off may also
// stop answering.
func switched(ctx context.Context, c *cast.Client, was bool) error {
	for range 20 {
		quick, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := c.Refresh(quick)
		cancel()
		if c.Status().Standby != was || err != nil && !was {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return errors.New("the TV took the command but did not switch")
}

// stuck explains a TV whose service does not answer. Nothing but switching the
// TV gets it going again.
func stuck(err error) error {
	log.Printf("power: %v", err)
	return errors.New("the TV's remote control service is stuck. Switch the TV off and on once with its own remote, then try again")
}

var pinRE = regexp.MustCompile(`^[0-9]{4,8}$`)

// pair finishes pairing with the PIN on the screen of the TV.
func (p *player) pair(pin string) error {
	return p.do("", func(ctx context.Context) error {
		p.mu.Lock()
		x, tv := p.pairing, p.pairTV
		p.mu.Unlock()
		if x == nil {
			return errors.New("press the power button first")
		}
		if !pinRE.MatchString(pin) {
			return errors.New("type the number that the TV shows")
		}
		keys, err := x.Grant(ctx, pin)
		if err != nil {
			return err
		}
		p.mu.Lock()
		p.pairing = nil
		p.mu.Unlock()
		return p.app.savePowerKeys(tv, keys)
	})
}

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
			c, err := p.connect(ctx, true)
			if err != nil {
				return err
			}
			p.setPower(true)
			// Some wake up with the screen still off. Give it time to come on
			// before pressing the key, which would switch it off again.
			if switched(ctx, c, true) == nil {
				return nil
			}
			tv := p.app.tv()
			host, _, err := net.SplitHostPort(tv.Addr)
			if keys := p.app.powerKeys(tv); err == nil && keys != nil {
				return philips.Power(ctx, host, keys)
			}
			return nil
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

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

func (p *player) setPower(on bool) { p.mu.Lock(); p.tvPower = onOff(on); p.mu.Unlock() }

// watchPower keeps track of whether the TV is on, so that the page can show it.
// It stays connected, as the TV then tells about a change by itself.
func (p *player) watchPower() {
	for ; ; time.Sleep(4 * time.Second) {
		addr := p.app.tv().Addr
		if addr == "" {
			continue
		}
		p.mu.Lock()
		connected := p.client != nil
		p.mu.Unlock()
		if !connected {
			// Knock first. This takes long when the TV is off, so no command
			// has to wait for it.
			c, err := net.DialTimeout("tcp", addr, 2*time.Second)
			if err != nil {
				if p.op.TryLock() { // a command may be switching it on
					p.setPower(false)
					p.op.Unlock()
				}
				continue
			}
			c.Close()
		}
		if p.op.TryLock() {
			p.checkPower()
			p.op.Unlock()
		}
	}
}

// checkPower looks once. The caller holds p.op.
func (p *player) checkPower() {
	p.mu.Lock()
	c, playing := p.client, p.sess != nil
	p.mu.Unlock()
	if playing { // follow looks after the connection
		p.setPower(true)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if c != nil {
		if c.Refresh(ctx) == nil {
			p.setPower(true)
			return
		}
		c.Close()
		p.mu.Lock()
		p.client = nil
		p.mu.Unlock()
		return // knock again next time
	}
	c, err := p.dialTV(ctx)
	if err == nil {
		p.mu.Lock()
		p.client = c
		p.mu.Unlock()
	}
	p.setPower(err == nil)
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

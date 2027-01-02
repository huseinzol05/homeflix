package app

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/huseinzol05/homeflix/androidtv"
	"github.com/huseinzol05/homeflix/cast"
)

// Cast can switch a TV on but not off. Android TVs have a service for that, which
// wants to be paired once with a code from the screen.

func (a *App) powerPath() string { return filepath.Join(a.dir, "androidtv.json") }

// powerID is what the keys of a TV are kept under.
func powerID(d cast.Device) string {
	if d.ID != "" {
		return d.ID
	}
	return d.Name
}

func (a *App) powerKeys(d cast.Device) *androidtv.Keys {
	all := map[string]*androidtv.Keys{}
	if b, err := os.ReadFile(a.powerPath()); err == nil {
		json.Unmarshal(b, &all)
	}
	return all[powerID(d)]
}

func (a *App) savePowerKeys(d cast.Device, k *androidtv.Keys) error {
	all := map[string]*androidtv.Keys{}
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
// whether the TV has to be paired first; then it shows a code.
func (p *player) power() (pair bool, err error) {
	err = p.do("Asking the TV", func(ctx context.Context) error {
		p.mu.Lock()
		off := p.tvPower == "off"
		p.mu.Unlock()
		c, err := p.connect(ctx, off)
		if _, no := err.(errApart); err != nil && !off && !no { // it went off just now
			off = true
			c, err = p.connect(ctx, true)
		}
		if err != nil {
			return err
		}
		if off || c.Status().Standby {
			if c.Status().Standby { // some light the screen when they wake up
				p.setBusy("Switching the TV on")
				if err := c.TurnOn(ctx); err != nil {
					return err
				}
			}
			p.setPower(true)
			return nil
		}
		tv := p.app.tv()
		host, _, err := net.SplitHostPort(tv.Addr)
		if err != nil {
			return err
		}
		keys := p.app.powerKeys(tv)
		if keys == nil {
			x, err := androidtv.Pair(ctx, host)
			if err != nil {
				log.Printf("pairing: %v", err)
				return errors.New("this TV cannot be switched off from here: only Android TVs and Google TVs can")
			}
			p.mu.Lock()
			old := p.pairing
			p.pairing, p.pairTV = x, tv
			p.mu.Unlock()
			if old != nil {
				old.Close()
			}
			time.AfterFunc(3*time.Minute, func() { p.endPairing(x) })
			pair = true
			return nil
		}
		p.setBusy("Switching the TV off")
		p.save()
		switch err = androidtv.Off(ctx, host, keys); {
		case errors.Is(err, androidtv.ErrChanged):
			p.app.findTV(ctx)
			return err
		case errors.Is(err, androidtv.ErrRefused):
			log.Printf("power: %v", err)
			if err := p.app.savePowerKeys(tv, nil); err != nil {
				return err
			}
			return errors.New("the TV has forgotten this computer. Press the button again to pair it")
		case errors.Is(err, androidtv.ErrStillOn):
			return err
		case err != nil:
			log.Printf("power: %v", err)
			return errors.New("the TV's remote control service does not answer. Use its own remote this time")
		}
		p.mu.Lock()
		p.sess = nil // or the watcher would start it again
		p.mu.Unlock()
		quick, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		c.Refresh(quick)
		p.setPower(false)
		return nil
	})
	return pair, err
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

func (p *player) setPower(on bool) { p.mu.Lock(); p.tvPower, p.apart = onOff(on), ""; p.mu.Unlock() }

// watchPower keeps track of whether the TV is on, so that the page can show it.
// It stays connected, as the TV then tells about a change by itself.
func (p *player) watchPower() {
	var looked time.Time
	look := func() { // it may have a new address, or this Mac a new network
		if time.Since(looked) > 15*time.Second {
			looked = time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			p.app.findTV(ctx)
		}
	}
	for ; ; time.Sleep(4 * time.Second) {
		addr := p.app.tv().Addr
		if addr == "" {
			look()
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
					p.mu.Lock()
					same := p.client == nil
					p.mu.Unlock()
					if same && p.app.tv().Addr == addr { // or it was another TV
						p.missed()
					}
					p.op.Unlock()
				}
				look()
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
			p.setPower(!c.Status().Standby)
			return
		}
		p.missed()
		c.Close()
		p.mu.Lock()
		p.client = nil
		p.mu.Unlock()
		return // knock again next time
	}
	c, err := p.dialTV(ctx)
	if err != nil {
		p.missed()
		return
	}
	p.mu.Lock()
	p.client = c
	p.mu.Unlock()
	p.setPower(!c.Status().Standby)
}

// endPairing gives up x, or with nil whatever pairing is going on.
func (p *player) endPairing(x *androidtv.Pairing) {
	p.mu.Lock()
	if x == nil {
		x = p.pairing
	}
	if p.pairing == x {
		p.pairing = nil
	}
	p.mu.Unlock()
	if x != nil {
		x.Close()
	}
}

// pair finishes pairing with the code on the screen of the TV.
func (p *player) pair(code string) error {
	return p.do("", func(ctx context.Context) error {
		p.mu.Lock()
		x, tv := p.pairing, p.pairTV
		p.mu.Unlock()
		if x == nil {
			return errors.New("press the power button first")
		}
		keys, err := x.Grant(code)
		if errors.Is(err, androidtv.ErrCode) {
			return err // it can be typed again
		}
		p.endPairing(x)
		if err != nil {
			log.Printf("pairing: %v", err)
			return errors.New("the TV gave up waiting. Press the power button for a new code")
		}
		return p.app.savePowerKeys(tv, keys)
	})
}

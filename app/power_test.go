package app

import (
	"net"
	"os"
	"testing"
	"time"

	"github.com/huseinzol05/homeflix/androidtv"
	"github.com/huseinzol05/homeflix/cast"
)

func TestPowerKeys(t *testing.T) {
	a := &App{dir: t.TempDir()}
	one, two := cast.Device{Name: "TV", ID: "uuid:a"}, cast.Device{Name: "TV", ID: "uuid:b"}
	if a.powerKeys(one) != nil {
		t.Error("keys out of nowhere")
	}
	if err := a.savePowerKeys(one, &androidtv.Keys{Cert: "c", Key: "k"}); err != nil {
		t.Fatal(err)
	}
	one.Addr = "192.168.1.99:8009" // another address, the same TV
	if k := a.powerKeys(one); k == nil || k.Key != "k" {
		t.Errorf("keys %+v", k)
	}
	if a.powerKeys(two) != nil {
		t.Error("another TV with the same name got the keys")
	}
	if i, err := os.Stat(a.powerPath()); err != nil || i.Mode().Perm() != 0o600 {
		t.Errorf("%v %v", i, err)
	}
	a.savePowerKeys(one, nil)
	if a.powerKeys(one) != nil {
		t.Error("the keys were not forgotten")
	}
}

func TestPowerState(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a := &App{dir: t.TempDir()}
	a.player = &player{app: a}
	if s := a.player.state().Power; s != "" {
		t.Errorf("%q before looking", s)
	}
	a.set.TV = cast.Device{Name: "TV", Addr: l.Addr().String()}
	l.Close() // nobody answers
	go a.player.watchPower()
	for i := 0; a.player.state().Power != "off"; i++ {
		if i > 50 {
			t.Fatal("a TV that does not answer is off")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

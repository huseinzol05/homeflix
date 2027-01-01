package app

import (
	"os"
	"testing"

	"github.com/huseinzol05/homeflix/cast"
	"github.com/huseinzol05/homeflix/philips"
)

func TestPowerKeys(t *testing.T) {
	a := &App{dir: t.TempDir()}
	one, two := cast.Device{Name: "TV", ID: "uuid:a"}, cast.Device{Name: "TV", ID: "uuid:b"}
	if a.powerKeys(one) != nil {
		t.Error("keys out of nowhere")
	}
	if err := a.savePowerKeys(one, &philips.Keys{User: "u", Pass: "p"}); err != nil {
		t.Fatal(err)
	}
	one.Addr = "192.168.1.99:8009" // another address, the same TV
	if k := a.powerKeys(one); k == nil || k.Pass != "p" {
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

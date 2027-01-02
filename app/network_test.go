package app

import (
	"net"
	"strings"
	"testing"
)

func TestApart(t *testing.T) {
	nets := func(l ...string) (out []net.Addr) {
		for _, s := range l {
			ip, n, err := net.ParseCIDR(s)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, &net.IPNet{IP: ip, Mask: n.Mask})
		}
		return out
	}
	const tv = "192.168.1.6:8009"
	if got := apart(tv, nets("127.0.0.1/8", "100.64.0.9/32", "192.168.1.20/24")); got != "" {
		t.Errorf("they are together, but got %q", got)
	}
	if got := apart(tv, nets("127.0.0.1/8", "100.64.0.9/32", "192.168.50.20/22")); !strings.Contains(got, "192.168.1.6") || !strings.Contains(got, "192.168.50.20") {
		t.Errorf("got %q", got)
	}
	p := &player{app: &App{}}
	p.app.set.TV.Addr = "203.0.113.6:8009" // never on a network of ours
	if p.missed(); p.state().Power != "" || p.state().Apart == "" {
		t.Errorf("got %+v", p.state())
	}
	if p.setPower(true); p.state().Power != "on" || p.state().Apart != "" {
		t.Errorf("got %+v", p.state())
	}
	if apart(tv, nets("127.0.0.1/8")) == "" || apart("", nets("127.0.0.1/8")) != "" {
		t.Error("without a network, and without a TV")
	}
}

package cast

import (
	"net"
	"testing"
)

func TestParseARP(t *testing.T) {
	for out, want := range map[string]string{
		"? (10.0.0.5) at 2:0:5e:10:0:1 on en0 ifscope [ethernet]":  "02:00:5e:10:00:01",
		"? (10.0.0.5) at (incomplete) on en0 ifscope [ethernet]":   "",
		"? (10.0.0.5) at ff:ff:ff:ff:ff:ff on en0 ifscope [ether]": "",
		"10.0.0.5 (10.0.0.5) -- no entry":                          "",
	} {
		if got := parseARP(out); got != want {
			t.Errorf("parseARP(%q) = %q", out, got)
		}
	}
	mac, _ := net.ParseMAC("02:00:5e:10:00:01")
	if p := wakePacket(mac); len(p) != 102 || p[5] != 255 || p[6] != 2 || p[101] != 1 {
		t.Errorf("packet %x", p)
	}
}

package cast

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var macRE = regexp.MustCompile(` at ([0-9a-fA-F:]+) `)

// HardwareAddr returns the network card address of a device this computer talked
// to just now, or "". Waking the device needs it, and then it is too late to ask.
func HardwareAddr(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || net.ParseIP(host) == nil {
		return ""
	}
	out, err := exec.Command("arp", "-n", host).Output()
	if err != nil {
		return ""
	}
	return parseARP(string(out))
}

func parseARP(out string) string {
	m := macRE.FindStringSubmatch(out)
	if m == nil {
		return ""
	}
	parts := strings.Split(m[1], ":") // macOS leaves out leading zeros
	if len(parts) != 6 {
		return ""
	}
	mac := net.HardwareAddr{}
	for _, p := range parts {
		n, err := strconv.ParseUint(p, 16, 8)
		if err != nil {
			return ""
		}
		mac = append(mac, byte(n))
	}
	if bytes.Equal(mac, make([]byte, 6)) || bytes.Equal(mac, bytes.Repeat([]byte{255}, 6)) {
		return ""
	}
	return mac.String()
}

func wakePacket(mac net.HardwareAddr) []byte {
	return append(bytes.Repeat([]byte{255}, 6), bytes.Repeat(mac, 16)...)
}

// Wake switches a sleeping device on with Wake-on-LAN and waits until it
// answers at addr. Many TVs only listen when that is allowed in their settings.
func Wake(ctx context.Context, mac, addr string) error {
	hw, err := net.ParseMAC(mac)
	if err != nil || len(hw) != 6 {
		return errors.New("the TV's network card address is not known yet")
	}
	for {
		sendWake(hw, addr)
		d := net.Dialer{Timeout: time.Second}
		if c, err := d.DialContext(ctx, "tcp", addr); err == nil {
			c.Close()
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func sendWake(mac net.HardwareAddr, addr string) {
	host, _, _ := net.SplitHostPort(addr)
	to := []net.IP{net.IPv4bcast}
	if ip := net.ParseIP(host); ip != nil {
		to = append(to, ip)
	}
	nets, _ := net.InterfaceAddrs()
	for _, a := range nets {
		n, ok := a.(*net.IPNet)
		if !ok || n.IP.To4() == nil || n.IP.IsLoopback() {
			continue
		}
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: n.IP})
		if err != nil {
			continue
		}
		all := make(net.IP, 4) // everyone on this network
		for i, b := range n.IP.To4() {
			all[i] = b | ^n.Mask[len(n.Mask)-4+i]
		}
		for _, ip := range append([]net.IP{all}, to...) {
			c.WriteToUDP(wakePacket(mac), &net.UDPAddr{IP: ip, Port: 9})
		}
		c.Close()
	}
}

package app

import (
	"fmt"
	"net"
)

// apart explains that the TV is on another network than this computer, or
// returns "" when it is not. Even if the TV can be reached there, it could not
// fetch the movie from here.
func apart(tv string, mine []net.Addr) string {
	host, _, _ := net.SplitHostPort(tv)
	ip, here := net.ParseIP(host), ""
	if ip == nil || ip.IsLoopback() {
		return ""
	}
	for _, a := range mine {
		n, ok := a.(*net.IPNet)
		if !ok || n.IP.To4() == nil || n.IP.IsLoopback() {
			continue
		}
		if n.Contains(ip) {
			return ""
		}
		if ones, _ := n.Mask.Size(); ones < 32 && here == "" && n.IP.IsPrivate() { // not a VPN
			here = n.IP.String()
		}
	}
	if here == "" {
		return "this Mac is not connected to the network of the TV"
	}
	return fmt.Sprintf("the TV was last seen at %s, but this Mac is at %s, which is another network. Put both on the same Wi-Fi", host, here)
}

// errApart is the explanation as an error. Trying again does not help then.
type errApart string

func (e errApart) Error() string { return string(e) }

func (a *App) apart() string {
	mine, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	return apart(a.tv().Addr, mine)
}

// missed notes that the TV did not answer: it is off, unless it is on another
// network, where nobody can tell from here.
func (p *player) missed() {
	why := p.app.apart()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tvPower, p.apart = "off", why; why != "" {
		p.tvPower = ""
	}
}

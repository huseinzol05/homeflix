package cast

import (
	"bufio"
	"context"
	"encoding/xml"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// Device is a TV found on the network.
type Device struct {
	Name string `json:"name"`
	Addr string `json:"addr"`
	ID   string `json:"id"`  // stays the same when the address changes
	MAC  string `json:"mac"` // of its network card, to wake it up
}

// Discover looks for Cast devices on every network this computer is on.
func Discover(ctx context.Context, wait time.Duration) []Device {
	ctx, cancel := context.WithTimeout(ctx, wait+4*time.Second)
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	found := map[string]Device{}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok || n.IP.To4() == nil || n.IP.IsLoopback() {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for host, location := range search(n.IP, wait) {
				if name, id := describe(ctx, location); name != "" {
					mu.Lock()
					found[host] = Device{Name: name, Addr: net.JoinHostPort(host, "8009"), ID: id}
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	out := []Device{}
	for _, d := range found {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func search(ip net.IP, wait time.Duration) map[string]string {
	out := map[string]string{}
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip})
	if err != nil {
		return out
	}
	defer c.Close()
	q := "M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\nMX: 1\r\nST: urn:dial-multiscreen-org:service:dial:1\r\n\r\n"
	to := &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 1900}
	c.WriteToUDP([]byte(q), to)
	c.WriteToUDP([]byte(q), to)
	c.SetReadDeadline(time.Now().Add(wait))
	buf := make([]byte, 4096)
	for {
		n, from, err := c.ReadFromUDP(buf)
		if err != nil {
			return out
		}
		r, err := http.ReadResponse(bufio.NewReader(strings.NewReader(string(buf[:n]))), nil)
		if err != nil {
			continue
		}
		// Only follow an address on the device that answered.
		loc := r.Header.Get("Location")
		if u, err := url.Parse(loc); err == nil && u.Scheme == "http" && u.Hostname() == from.IP.String() && u.Port() == "8008" {
			out[from.IP.String()] = loc
		}
	}
}

func describe(ctx context.Context, location string) (name, id string) {
	req, err := http.NewRequestWithContext(ctx, "GET", location, nil)
	if err != nil {
		return "", ""
	}
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", ""
	}
	defer r.Body.Close()
	var d struct {
		Name string `xml:"device>friendlyName"`
		ID   string `xml:"device>UDN"`
	}
	if xml.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&d) != nil {
		return "", ""
	}
	return d.Name, d.ID
}

// Identify returns the ID of the Cast device at addr, or "" if it does not say.
func Identify(ctx context.Context, addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	_, id := describe(ctx, "http://"+net.JoinHostPort(host, "8008")+"/ssdp/device-desc.xml")
	return id
}

// Match finds the device d again among those on the network now: by its ID, or
// by its name when the ID is not known and only one has that name.
func (d Device) Match(now []Device) (Device, bool) {
	var same []Device
	for _, n := range now {
		if d.ID != "" && n.ID == d.ID {
			return n, true
		}
		if n.Name == d.Name && (d.ID == "" || n.ID == "") {
			same = append(same, n)
		}
	}
	if len(same) == 1 {
		return same[0], true
	}
	return Device{}, false
}

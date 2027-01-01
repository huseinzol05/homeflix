// Package dlna controls a TV's own media player (a UPnP MediaRenderer).
package dlna

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Renderer is one TV.
type Renderer struct {
	Name     string
	services map[string]service
}

type service struct{ typ, control string }

// Open reads the TV's description, for example
// "http://192.168.1.20:49153/nmrDescription.xml".
func Open(ctx context.Context, location string) (*Renderer, error) {
	base, err := url.Parse(location)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "GET", location, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var d struct {
		Name     string `xml:"device>friendlyName"`
		Services []struct {
			Type    string `xml:"serviceType"`
			Control string `xml:"controlURL"`
		} `xml:"device>serviceList>service"`
	}
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&d); err != nil {
		return nil, err
	}
	r := &Renderer{Name: d.Name, services: map[string]service{}}
	for _, s := range d.Services {
		parts := strings.Split(s.Type, ":")
		u, err := base.Parse(s.Control)
		if len(parts) < 2 || err != nil || u.Host != base.Host {
			continue
		}
		r.services[parts[len(parts)-2]] = service{s.Type, u.String()}
	}
	if r.services["AVTransport"].control == "" {
		return nil, errors.New("this TV has no player to control")
	}
	return r, nil
}

var client = &http.Client{Timeout: 10 * time.Second}

// Error is a refusal by the TV.
type Error struct {
	Action, Code, Text string
}

func (e *Error) Error() string {
	return fmt.Sprintf("the TV refused %s (%s %s)", e.Action, e.Code, e.Text)
}

// call runs one action. args are name, value pairs, in the order UPnP wants.
func (r *Renderer) call(ctx context.Context, svc, action string, args ...string) (map[string]string, error) {
	s, ok := r.services[svc]
	if !ok {
		return nil, fmt.Errorf("the TV has no %s service", svc)
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, `<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body><u:%s xmlns:u="%s"><InstanceID>0</InstanceID>`, action, s.typ)
	for i := 0; i+1 < len(args); i += 2 {
		fmt.Fprintf(&b, "<%s>%s</%s>", args[i], escape(args[i+1]), args[i])
	}
	fmt.Fprintf(&b, "</u:%s></s:Body></s:Envelope>", action)
	req, err := http.NewRequestWithContext(ctx, "POST", s.control, &b)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header["SOAPACTION"] = []string{`"` + s.typ + "#" + action + `"`}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out := map[string]string{}
	d := xml.NewDecoder(io.LimitReader(resp.Body, 1<<20))
	name := ""
	for {
		t, err := d.Token()
		if err != nil {
			break
		}
		switch t := t.(type) {
		case xml.StartElement:
			name = t.Name.Local
		case xml.CharData:
			if name != "" {
				out[name] += string(t)
			}
		case xml.EndElement:
			name = ""
		}
	}
	if resp.StatusCode != 200 {
		return nil, &Error{action, out["errorCode"], out["errorDescription"]}
	}
	return out, nil
}

func escape(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

// Features tells the TV that it may ask for any part of the file.
const Features = "DLNA.ORG_OP=01;DLNA.ORG_CI=0;DLNA.ORG_FLAGS=01700000000000000000000000000000"

// Load gives the TV a file to play.
func (r *Renderer) Load(ctx context.Context, uri, contentType, title string, size int64, duration float64) error {
	meta := fmt.Sprintf(`<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/"><item id="1" parentID="0" restricted="1"><dc:title>%s</dc:title><upnp:class>object.item.videoItem.movie</upnp:class><res protocolInfo="http-get:*:%s:%s" size="%d" duration="%s.000">%s</res></item></DIDL-Lite>`,
		escape(title), contentType, Features, size, Clock(duration), escape(uri))
	_, err := r.call(ctx, "AVTransport", "SetAVTransportURI", "CurrentURI", uri, "CurrentURIMetaData", meta)
	return err
}

func (r *Renderer) Play(ctx context.Context) error {
	_, err := r.call(ctx, "AVTransport", "Play", "Speed", "1")
	return err
}

func (r *Renderer) Pause(ctx context.Context) error {
	_, err := r.call(ctx, "AVTransport", "Pause")
	return err
}

func (r *Renderer) Stop(ctx context.Context) error {
	_, err := r.call(ctx, "AVTransport", "Stop")
	return err
}

func (r *Renderer) Seek(ctx context.Context, seconds float64) error {
	_, err := r.call(ctx, "AVTransport", "Seek", "Unit", "REL_TIME", "Target", Clock(seconds))
	return err
}

// State is PLAYING, PAUSED_PLAYBACK, TRANSITIONING, STOPPED or NO_MEDIA_PRESENT.
func (r *Renderer) State(ctx context.Context) (string, error) {
	out, err := r.call(ctx, "AVTransport", "GetTransportInfo")
	return out["CurrentTransportState"], err
}

// Position is the player's clock, which most TVs give in whole seconds.
func (r *Renderer) Position(ctx context.Context) (at, duration float64, err error) {
	out, err := r.call(ctx, "AVTransport", "GetPositionInfo")
	return parseClock(out["RelTime"]), parseClock(out["TrackDuration"]), err
}

// Clock writes seconds as H:MM:SS.
func Clock(s float64) string {
	n := int(s)
	return fmt.Sprintf("%d:%02d:%02d", n/3600, n/60%60, n%60)
}

func parseClock(s string) float64 {
	t := 0.0
	for _, p := range strings.Split(s, ":") {
		v, err := strconv.ParseFloat(p, 64)
		if err != nil {
			return 0
		}
		t = t*60 + v
	}
	return t
}

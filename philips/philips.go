// Package philips switches Philips Android TVs on and off through the service
// that the maker's own remote control app uses.
package philips

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// appKey signs the PIN. It is the same in every copy of the maker's app, and
// known from open source projects such as ha-philipsjs; it protects nothing.
const appKey = "ZmVay1EQVFOaZhwQ4Kv81ypLAZNczV9sG4KkseXWn1NEk6cXmPKO/MCa9sryslvLCFMnNe4Z4CPXzToowvhHvA=="

// Keys let this computer control one TV.
type Keys struct {
	User string `json:"user"`
	Pass string `json:"pass"`
	Cert string `json:"cert"` // SHA-256 of the TV's own certificate
}

// Supported reports whether the TV at host has the service.
func Supported(ctx context.Context, host string) bool {
	req, err := http.NewRequestWithContext(ctx, "GET", "http://"+host+":1925/6/system", nil)
	if err != nil {
		return false
	}
	r, err := (&http.Client{Timeout: 4 * time.Second}).Do(req)
	if err != nil {
		return false
	}
	defer r.Body.Close()
	var s struct {
		Featuring struct {
			System struct {
				Pairing string `json:"pairing_type"`
			} `json:"systemfeatures"`
		} `json:"featuring"`
	}
	return json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&s) == nil && s.Featuring.System.Pairing == "digest_auth_pairing"
}

// Pairing waits for the PIN that the TV shows.
type Pairing struct {
	base   string
	keys   Keys
	stamp  json.Number
	device map[string]string
}

// Pair makes the TV show a PIN.
func Pair(ctx context.Context, host string) (*Pairing, error) { return pair(ctx, base(host)) }

func base(host string) string { return "https://" + host + ":1926/6/" }

func pair(ctx context.Context, base string) (*Pairing, error) {
	id := make([]byte, 8)
	rand.Read(id)
	p := &Pairing{base: base, keys: Keys{User: hex.EncodeToString(id)}}
	p.device = map[string]string{"device_name": "Homeflix", "device_os": "macOS", "app_name": "Homeflix", "type": "native", "app_id": "homeflix", "id": p.keys.User}
	var out struct {
		Error string      `json:"error_id"`
		Key   string      `json:"auth_key"`
		Stamp json.Number `json:"timestamp"`
	}
	in := map[string]any{"scope": []string{"read", "write", "control"}, "device": p.device, "access": map[string]any{"scope": []string{"read", "write", "control"}}}
	if err := call(ctx, &p.keys, "POST", base+"pair/request", in, &out); err != nil {
		return nil, err
	}
	if out.Error != "SUCCESS" || out.Key == "" {
		return nil, fmt.Errorf("the TV did not show a PIN (%s)", out.Error)
	}
	p.keys.Pass, p.stamp = out.Key, out.Stamp
	return p, nil
}

// Grant finishes pairing with the PIN.
func (p *Pairing) Grant(ctx context.Context, pin string) (*Keys, error) {
	key, err := base64.StdEncoding.DecodeString(appKey)
	if err != nil {
		return nil, err
	}
	h := hmac.New(sha1.New, key)
	h.Write([]byte(p.stamp.String() + pin))
	var out struct {
		Error string `json:"error_id"`
	}
	err = call(ctx, &p.keys, "POST", p.base+"pair/grant", map[string]any{"device": p.device, "auth": map[string]any{
		"auth_appId": "1", "auth_timestamp": p.stamp, "auth_signature": base64.StdEncoding.EncodeToString(h.Sum(nil)), "pin": pin}}, &out)
	if err != nil {
		return nil, err
	}
	if out.Error != "SUCCESS" {
		return nil, errors.New("the TV did not accept that PIN")
	}
	return &p.keys, nil
}

// Power presses the power key, which switches the TV off when it is on and the
// other way round. Asking for the state first is no use: some of these TVs never
// answer that.
func Power(ctx context.Context, host string, k *Keys) error {
	return call(ctx, k, "POST", base(host)+"input/key", map[string]string{"key": "Standby"}, nil)
}

// ErrChanged means that another device answers at the address.
var ErrChanged = errors.New("another device has the address of the TV")

// ErrRefused means that the TV has forgotten this computer.
var ErrRefused = errors.New("the TV wants to be paired again")

func call(ctx context.Context, k *Keys, method, address string, in, out any) error {
	body := []byte(nil)
	if in != nil {
		body, _ = json.Marshal(in)
	}
	// The TV signs its own certificate: trust the one it had while pairing.
	t := &http.Transport{MaxConnsPerHost: 1, TLSHandshakeTimeout: 6 * time.Second, TLSClientConfig: &tls.Config{InsecureSkipVerify: true, VerifyConnection: func(s tls.ConnectionState) error {
		if len(s.PeerCertificates) == 0 {
			return errors.New("the TV has no certificate")
		}
		sum := sha256.Sum256(s.PeerCertificates[0].Raw)
		if got := hex.EncodeToString(sum[:]); k.Cert == "" {
			k.Cert = got
		} else if k.Cert != got {
			return ErrChanged
		}
		return nil
	}}}
	// The TV serves one connection at a time. One left open blocks it for everyone.
	defer t.CloseIdleConnections()
	c := &http.Client{Transport: t, Timeout: 8 * time.Second}
	auth := ""
	for {
		req, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		r, err := c.Do(req)
		if err != nil {
			return err
		}
		b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		r.Body.Close()
		if err != nil {
			return err
		}
		if r.StatusCode == 401 {
			if auth != "" || k.Pass == "" {
				return ErrRefused
			}
			if auth = digest(r.Header.Get("WWW-Authenticate"), k, method, req.URL.RequestURI()); auth == "" {
				return ErrRefused
			}
			continue
		}
		if r.StatusCode >= 300 {
			return fmt.Errorf("the TV answered %s", r.Status)
		}
		if out == nil {
			return nil
		}
		return json.Unmarshal(b, out)
	}
}

var fieldRE = regexp.MustCompile(`(\w+)="?([^",]*)"?`)

// digest answers an HTTP Digest challenge (MD5, qop auth).
func digest(challenge string, k *Keys, method, uri string) string {
	rest, ok := strings.CutPrefix(challenge, "Digest ")
	if !ok {
		return ""
	}
	f := map[string]string{}
	for _, m := range fieldRE.FindAllStringSubmatch(rest, -1) {
		f[m[1]] = m[2]
	}
	sum := func(s string) string { h := md5.Sum([]byte(s)); return hex.EncodeToString(h[:]) }
	b := make([]byte, 8)
	rand.Read(b)
	cnonce := hex.EncodeToString(b)
	a1, a2 := sum(k.User+":"+f["realm"]+":"+k.Pass), sum(method+":"+uri)
	out := fmt.Sprintf(`Digest username="%s", realm="%s", nonce="%s", uri="%s"`, k.User, f["realm"], f["nonce"], uri)
	if strings.Contains(f["qop"], "auth") {
		out += fmt.Sprintf(`, qop=auth, nc=00000001, cnonce="%s", response="%s"`, cnonce, sum(a1+":"+f["nonce"]+":00000001:"+cnonce+":auth:"+a2))
	} else {
		out += fmt.Sprintf(`, response="%s"`, sum(a1+":"+f["nonce"]+":"+a2))
	}
	if f["opaque"] != "" {
		out += fmt.Sprintf(`, opaque="%s"`, f["opaque"])
	}
	return out
}

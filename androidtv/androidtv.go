// Package androidtv switches an Android TV or Google TV off through the service
// that Google's own remote control app uses. It wants to be paired once, with a
// code from the screen. The messages are described in
// https://github.com/tronikos/androidtvremote2.
package androidtv

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"strings"
	"time"
)

const (
	remotePort  = "6466"
	pairingPort = "6467"

	// The power key, as on the TV's own remote. There is a key that only switches
	// off, but not every TV listens to it.
	keyPower = 26

	// What Google's app says it can do: ping, keys, power, volume, links. With
	// less, a TV ignored the power key.
	features = 1 | 2 | 32 | 64 | 512
)

// Keys let this computer control one TV.
type Keys struct {
	Cert string `json:"cert"` // PEM, known to the TV since pairing
	Key  string `json:"key"`
	TV   string `json:"tv"` // SHA-256 of the TV's certificate
}

var (
	// ErrRefused means that the TV does not know this computer any more.
	ErrRefused = errors.New("the TV wants to be paired again")
	// ErrChanged means that another device answers at the address.
	ErrChanged = errors.New("another device has the address of the TV")
	// ErrCode means that the code was wrong.
	ErrCode = errors.New("that is not the code on the TV")
	// ErrStillOn means that the TV did not do what it was told.
	ErrStillOn = errors.New("the TV took the command but is still on")
)

func newKeys() (*Keys, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	t := &x509.Certificate{SerialNumber: big.NewInt(now.UnixNano()), Subject: pkix.Name{CommonName: "Homeflix"}, DNSNames: []string{"homeflix"},
		NotBefore: now.Add(-24 * time.Hour), NotAfter: now.AddDate(20, 0, 0), BasicConstraintsValid: true, IsCA: true, MaxPathLenZero: true}
	der, err := x509.CreateCertificate(rand.Reader, t, t, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	return &Keys{Cert: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		Key: string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))}, nil
}

// dial connects as the owner of k, to the TV that k is for.
func dial(ctx context.Context, addr string, k *Keys) (*tls.Conn, error) {
	mine, err := tls.X509KeyPair([]byte(k.Cert), []byte(k.Key))
	if err != nil {
		return nil, err
	}
	changed := false
	d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 5 * time.Second}, Config: &tls.Config{
		InsecureSkipVerify: true, // the TV signs its own: trust the one it had while pairing
		// Always send it, whatever the TV says it accepts.
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &mine, nil },
		VerifyConnection: func(s tls.ConnectionState) error {
			if len(s.PeerCertificates) == 0 {
				return errors.New("the TV has no certificate")
			}
			sum := sha256.Sum256(s.PeerCertificates[0].Raw)
			if got := hex.EncodeToString(sum[:]); k.TV == "" {
				k.TV = got
			} else if k.TV != got {
				changed = true
				return ErrChanged
			}
			return nil
		},
	}}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	c, err := d.DialContext(ctx, "tcp", addr)
	if changed {
		return nil, ErrChanged
	}
	if err != nil {
		return nil, refused(err)
	}
	return c.(*tls.Conn), nil
}

// refused recognises how a TV turns away a certificate it does not know.
func refused(err error) error {
	if e := new(net.OpError); errors.As(err, &e) && e.Op == "remote error" {
		return fmt.Errorf("%w (%v)", ErrRefused, err)
	}
	return err
}

// Pairing waits for the code that the TV shows.
type Pairing struct {
	conn *tls.Conn
	keys *Keys
}

// Pair makes the TV show a code. Close the pairing when it is not finished.
func Pair(ctx context.Context, host string) (*Pairing, error) {
	return pair(ctx, net.JoinHostPort(host, pairingPort))
}

func pair(ctx context.Context, addr string) (*Pairing, error) {
	k, err := newKeys()
	if err != nil {
		return nil, err
	}
	c, err := dial(ctx, addr, k)
	if err != nil {
		return nil, err
	}
	p := &Pairing{conn: c, keys: k}
	c.SetDeadline(time.Now().Add(15 * time.Second))
	hexCode := join(number(1, 3), number(2, 6)) // six hexadecimal digits
	for _, step := range []struct {
		say    []byte
		answer int
	}{
		{field(10, join(field(1, []byte("atvremote")), field(2, []byte("Homeflix")))), 11}, // request
		{field(20, join(field(1, hexCode), number(3, 1))), 20},                             // options
		{field(30, join(field(1, hexCode), number(2, 1))), 31},                             // configuration
	} {
		if err := p.ask(step.say, step.answer); err != nil {
			c.Close()
			return nil, err
		}
	}
	c.SetDeadline(time.Time{})
	return p, nil
}

func (p *Pairing) ask(say []byte, answer int) error {
	if err := send(p.conn, join(number(1, 2), number(2, 200), say)); err != nil {
		return err
	}
	m, err := receive(p.conn)
	if err != nil {
		return err
	}
	if s := m.number(2); s != 200 {
		return fmt.Errorf("the TV refused to pair (%d)", s)
	}
	if _, ok := m[answer]; !ok {
		return errors.New("the TV answered something unexpected while pairing")
	}
	return nil
}

// Grant finishes pairing with the code on the TV. After ErrCode it can be tried
// again.
func (p *Pairing) Grant(code string) (*Keys, error) {
	secret, err := p.secret(code)
	if err != nil {
		return nil, err
	}
	p.conn.SetDeadline(time.Now().Add(10 * time.Second))
	if err := p.ask(field(40, field(1, secret)), 41); err != nil {
		return nil, err
	}
	p.Close()
	return p.keys, nil
}

// Close takes the code off the screen.
func (p *Pairing) Close() { p.conn.Close() }

// secret proves that the code was seen. Its first two digits are a check.
func (p *Pairing) secret(code string) ([]byte, error) {
	b, err := hex.DecodeString(strings.TrimSpace(code))
	if err != nil || len(b) != 3 {
		return nil, ErrCode
	}
	block, _ := pem.Decode([]byte(p.keys.Cert))
	mine, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}
	sum := codeSum(mine, p.conn.ConnectionState().PeerCertificates[0], b[1:])
	if sum == nil {
		return nil, errors.New("the TV has a kind of key that is not supported")
	}
	if sum[0] != b[0] {
		return nil, ErrCode
	}
	return sum, nil
}

func codeSum(client, server *x509.Certificate, code []byte) []byte {
	h := sha256.New()
	for _, c := range []*x509.Certificate{client, server} {
		k, ok := c.PublicKey.(*rsa.PublicKey)
		if !ok {
			return nil
		}
		h.Write(k.N.Bytes())
		h.Write(big.NewInt(int64(k.E)).Bytes())
	}
	h.Write(code)
	return h.Sum(nil)
}

// Off switches the TV off and waits until it says so. It does nothing to a TV
// that is off.
func Off(ctx context.Context, host string, k *Keys) error {
	return off(ctx, net.JoinHostPort(host, remotePort), k)
}

func off(ctx context.Context, addr string, k *Keys) error {
	c, err := dial(ctx, addr, k)
	if err != nil {
		return err
	}
	defer c.Close()
	type news struct {
		m   message
		err error
	}
	heard, done := make(chan news), make(chan struct{})
	defer close(done)
	go func() {
		for {
			m, err := receive(c)
			select {
			case heard <- news{m, err}:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	c.SetWriteDeadline(time.Now().Add(15 * time.Second))
	active, pressed := uint64(features), false
	giveUp := time.NewTimer(8 * time.Second)
	defer giveUp.Stop()
	var press <-chan time.Time
	for {
		var n news
		select {
		case n = <-heard:
		case <-press: // it is still on
			press, pressed = nil, true
			if err := send(c, field(10, join(number(1, keyPower), number(2, 3)))); err != nil { // a short press
				return refused(err)
			}
			giveUp.Reset(8 * time.Second)
			continue
		case <-giveUp.C:
			if pressed {
				return ErrStillOn
			}
			return errors.New("the TV did not answer in time")
		case <-ctx.Done():
			return ctx.Err()
		}
		m, err := n.m, n.err
		if err != nil {
			if e := net.Error(nil); pressed && (errors.Is(err, io.EOF) || errors.As(err, &e)) { // it went to sleep without a word
				return nil
			}
			return refused(err)
		}
		var say []byte
		if b, ok := m[1]; ok { // configure
			theirs, err := parse(b.data)
			if err != nil {
				return err
			}
			active &= theirs.number(1)
			if active&2 == 0 {
				return errors.New("the TV takes no keys from here")
			}
			say = field(1, join(number(1, active), field(2, join(number(3, 1), field(4, []byte("1")), field(5, []byte("atvremote")), field(6, []byte("1.0.0"))))))
		} else if _, ok := m[2]; ok { // set active
			say = field(2, number(1, active))
		} else if b, ok := m[8]; ok { // ping
			ping, err := parse(b.data)
			if err != nil {
				return err
			}
			say = field(9, number(1, ping.number(1)))
		} else if b, ok := m[40]; ok { // ready, and whether it is on
			state, err := parse(b.data)
			if err != nil {
				return err
			}
			if state.number(1) == 0 {
				return nil
			}
			if !pressed && press == nil {
				press = time.After(settle) // or the key may get lost
			}
		}
		if say != nil {
			if err := send(c, say); err != nil {
				return refused(err)
			}
		}
	}
}

const settle = 700 * time.Millisecond

// What follows is the little of Protocol Buffers that is needed.

type value struct {
	n    uint64
	data []byte
}

type message map[int]value

func (m message) number(f int) uint64 { return m[f].n }

func number(f int, n uint64) []byte { return varint(varint(nil, uint64(f)<<3), n) }

func field(f int, b []byte) []byte {
	return append(varint(varint(nil, uint64(f)<<3|2), uint64(len(b))), b...)
}

func join(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

func varint(b []byte, n uint64) []byte {
	for ; n > 127; n >>= 7 {
		b = append(b, byte(n)|128)
	}
	return append(b, byte(n))
}

func parse(b []byte) (message, error) {
	m := message{}
	bad := errors.New("the TV sent something unreadable")
	next := func() (n uint64, ok bool) {
		for s := 0; len(b) > 0 && s < 64; s += 7 {
			c := b[0]
			b = b[1:]
			n |= uint64(c&127) << s
			if c < 128 {
				return n, true
			}
		}
		return 0, false
	}
	for len(b) > 0 {
		tag, ok := next()
		if !ok {
			return nil, bad
		}
		v, size := value{}, uint64(0)
		switch tag & 7 {
		case 0:
			if v.n, ok = next(); !ok {
				return nil, bad
			}
		case 1:
			size = 8
		case 2:
			if size, ok = next(); !ok {
				return nil, bad
			}
		case 5:
			size = 4
		default:
			return nil, bad
		}
		if size > uint64(len(b)) {
			return nil, bad
		}
		v.data, b = b[:size], b[size:]
		m[int(tag>>3)] = v
	}
	return m, nil
}

func send(c net.Conn, b []byte) error {
	_, err := c.Write(append(varint(nil, uint64(len(b))), b...))
	return err
}

func receive(c net.Conn) (message, error) {
	size, one := uint64(0), make([]byte, 1)
	for s := 0; ; s += 7 {
		if _, err := c.Read(one); err != nil {
			return nil, err
		}
		size |= uint64(one[0]&127) << s
		if one[0] < 128 {
			break
		}
		if s > 21 {
			return nil, errors.New("the TV sent something unreadable")
		}
	}
	if size > 1<<20 {
		return nil, errors.New("the TV sent something unreadable")
	}
	b := make([]byte, size)
	for n := 0; n < len(b); {
		i, err := c.Read(b[n:])
		if err != nil {
			return nil, err
		}
		n += i
	}
	return parse(b)
}

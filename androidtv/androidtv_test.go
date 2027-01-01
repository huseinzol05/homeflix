package androidtv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"
)

// tv is a TV that knows one computer once it is paired.
type tv struct {
	cert  tls.Certificate
	known []byte
	code  chan string
	keys  chan uint64
	off   bool
	late  bool // it goes off just before the key
}

func (s *tv) listen(t *testing.T, serve func(*tls.Conn) error) string {
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{s.cert}, ClientAuth: tls.RequireAnyClientCert})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				x := c.(*tls.Conn)
				if x.Handshake() == nil {
					serve(x)
				}
			}()
		}
	}()
	return l.Addr().String()
}

func (s *tv) pairing(c *tls.Conn) error {
	ok := join(number(1, 2), number(2, 200))
	for _, answer := range []int{11, 20, 31} {
		if _, err := receive(c); err != nil {
			return err
		}
		send(c, join(ok, field(answer, nil)))
	}
	me, _ := x509.ParseCertificate(s.cert.Certificate[0])
	client := c.ConnectionState().PeerCertificates[0]
	sum := codeSum(client, me, []byte{0xab, 0x01})
	s.code <- fmt.Sprintf("%02Xab01", sum[0])
	m, err := receive(c)
	if err != nil {
		return err
	}
	secret, _ := parse(m[40].data)
	if !bytes.Equal(secret[1].data, sum) {
		return send(c, join(number(1, 2), number(2, 402)))
	}
	s.known = client.Raw
	return send(c, join(ok, field(41, nil)))
}

func (s *tv) remote(c *tls.Conn) error {
	send(c, field(1, number(1, 639)))
	receive(c)
	send(c, field(2, nil))
	receive(c)
	send(c, field(8, number(1, 7)))
	if m, err := receive(c); err != nil {
		return err
	} else if p, _ := parse(m[9].data); p.number(1) != 7 {
		return errors.New("no answer to the ping")
	}
	if s.off {
		if s.late {
			send(c, field(40, number(1, 1)))
			time.Sleep(settle / 3)
		}
		send(c, field(40, number(1, 0)))
		if m, err := receive(c); err == nil {
			t := m[10]
			s.keys <- uint64(len(t.data)) + 1000
		}
		return nil
	}
	send(c, field(40, number(1, 1)))
	m, err := receive(c)
	if err != nil {
		return err
	}
	k, _ := parse(m[10].data)
	s.keys <- k.number(1)
	send(c, field(50, number(1, 2))) // something else in between
	return send(c, field(40, number(1, 0)))
}

func TestPairAndOff(t *testing.T) {
	k, err := newKeys()
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair([]byte(k.Cert), []byte(k.Key))
	if err != nil {
		t.Fatal(err)
	}
	s := &tv{cert: cert, code: make(chan string, 1), keys: make(chan uint64, 1)}
	ctx := context.Background()
	p, err := pair(ctx, s.listen(t, s.pairing))
	if err != nil {
		t.Fatal(err)
	}
	code := <-s.code
	wrong := "00" + code[2:]
	if code[:2] == "00" {
		wrong = "01" + code[2:]
	}
	for _, c := range []string{wrong, "", "xyz", "123"} {
		if _, err := p.Grant(c); !errors.Is(err, ErrCode) {
			t.Errorf("code %q: %v", c, err)
		}
	}
	mine, err := p.Grant(code)
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(cert.Certificate[0]); mine.TV != fmt.Sprintf("%x", sum) {
		t.Error("the TV's certificate was not kept")
	}
	addr := s.listen(t, s.remote)
	if err := off(ctx, addr, mine); err != nil {
		t.Fatal(err)
	}
	if got := <-s.keys; got != 26 {
		t.Errorf("key %d", got)
	}
	s.off = true
	for _, s.late = range []bool{false, true} {
		if err := off(ctx, addr, mine); err != nil {
			t.Error(err)
		}
		select {
		case k := <-s.keys:
			t.Errorf("a TV that is off got a key (%d, late %t): that switches it on", k, s.late)
		case <-time.After(settle + 200*time.Millisecond):
		}
	}
	other := *mine
	other.TV = "00"
	if err := off(ctx, addr, &other); !errors.Is(err, ErrChanged) {
		t.Errorf("another TV: %v", err)
	}
}

// A TV that forgot this computer ends the connection with an alert.
func TestRefused(t *testing.T) {
	k, _ := newKeys()
	cert, _ := tls.X509KeyPair([]byte(k.Cert), []byte(k.Key))
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: x509.NewCertPool()})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.(*tls.Conn).Handshake()
			c.Close()
		}
	}()
	me, _ := newKeys()
	if err := off(context.Background(), l.Addr().String(), me); !errors.Is(err, ErrRefused) {
		t.Error(err)
	}
}

// A TV that takes the connection and says nothing must not hold things up.
func TestSilent(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	me, _ := newKeys()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := off(ctx, l.Addr().String(), me); err == nil {
		t.Error("no error")
	}
}

package philips

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPair(t *testing.T) {
	var user string
	power := "On"
	say := func(w http.ResponseWriter, v any) { json.NewEncoder(w).Encode(v) }
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Device map[string]string `json:"device"`
			Auth   struct {
				Pin       string `json:"pin"`
				Signature string `json:"auth_signature"`
			} `json:"auth"`
			State string `json:"powerstate"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		if r.URL.Path == "/6/pair/request" {
			user = in.Device["id"]
			say(w, map[string]any{"error_id": "SUCCESS", "auth_key": "secret", "timestamp": 1234})
			return
		}
		// The client chooses its own nonce, so check by computing the same answer.
		auth := r.Header.Get("Authorization")
		f := map[string]string{}
		for _, m := range fieldRE.FindAllStringSubmatch(auth, -1) {
			f[m[1]] = m[2]
		}
		if f["username"] != user || f["nonce"] != "n1" || f["uri"] != r.URL.Path || len(f["response"]) != 32 || f["nc"] != "00000001" {
			w.Header().Set("WWW-Authenticate", `Digest realm="XTV", domain="/", nonce="n1", algorithm=MD5, qop="auth"`)
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/6/pair/grant":
			key, _ := base64.StdEncoding.DecodeString(appKey)
			h := hmac.New(sha1.New, key)
			h.Write([]byte("1234" + "0042"))
			if in.Auth.Pin != "0042" || in.Auth.Signature != base64.StdEncoding.EncodeToString(h.Sum(nil)) {
				say(w, map[string]any{"error_id": "INVALID_PIN"})
				return
			}
			say(w, map[string]any{"error_id": "SUCCESS"})
		case "/6/powerstate":
			if r.Method == "POST" {
				power = in.State
				return
			}
			say(w, map[string]string{"powerstate": power})
		}
	}))
	defer s.Close()
	ctx := context.Background()
	p, err := pair(ctx, s.URL+"/6/")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Grant(ctx, "1111"); err == nil {
		t.Error("a wrong PIN must be refused")
	}
	k, err := p.Grant(ctx, "0042")
	if err != nil {
		t.Fatal(err)
	}
	if err := call(ctx, k, "POST", s.URL+"/6/powerstate", map[string]string{"powerstate": "Standby"}, nil); err != nil || power != "Standby" {
		t.Errorf("power %s %v", power, err)
	}
	other := *k
	other.Cert = strings.Repeat("0", 64)
	if err := call(ctx, &other, "GET", s.URL+"/6/powerstate", nil, nil); !errors.Is(err, ErrChanged) {
		t.Errorf("another device at the same address must be refused, got %v", err)
	}
}

// The example from RFC 2617, without the part the client makes up.
func TestDigest(t *testing.T) {
	got := digest(`Digest realm="testrealm@host.com", nonce="dcd98b7102dd2f0e8b11d0f600bfb0c093", opaque="5ccc069c403ebaf9f0171e9517f40e41"`, &Keys{User: "Mufasa", Pass: "Circle Of Life"}, "GET", "/dir/index.html")
	if !strings.Contains(got, `response="670fd8c2df070c60b045671b8b24ff02"`) {
		t.Error(got)
	}
}

// A TV whose service is stuck takes the connection and says nothing. Giving up
// must close it, or it blocks the service for good.
func TestStuck(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	closed := make(chan bool, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		io.Copy(io.Discard, c) // until the other side closes
		closed <- true
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := call(ctx, &Keys{}, "GET", "https://"+l.Addr().String()+"/6/system", nil, nil); err == nil {
		t.Error("no error")
	}
	select {
	case <-closed:
	case <-time.After(8 * time.Second):
		t.Error("the connection stayed open")
	}
}

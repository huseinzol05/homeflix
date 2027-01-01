package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLocalOnly(t *testing.T) {
	h := local(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	for _, c := range []struct {
		method, host, origin, ctype string
		want                        int
	}{
		{"GET", "localhost:8484", "", "", 200},
		{"GET", "evil.example:8484", "", "", 403}, // DNS rebinding
		{"POST", "localhost:8484", "http://localhost:8484", "application/json", 200},
		{"POST", "localhost:8484", "http://evil.example", "application/json", 403},
		{"POST", "localhost:8484", "", "application/json", 403},
		{"POST", "localhost:8484", "http://localhost:8484", "text/plain", 403},
	} {
		r := httptest.NewRequest(c.method, "/", strings.NewReader("{}"))
		r.Host = c.host
		r.Header.Set("Origin", c.origin)
		r.Header.Set("Content-Type", c.ctype)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("%+v: got %d", c, w.Code)
		}
	}
}

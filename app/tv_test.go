package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/huseinzol05/homeflix/cast"
	"github.com/huseinzol05/homeflix/media"
)

// fakeTV answers like the media receiver of a TV, as far as the player needs it.
type fakeTV struct {
	mu     sync.Mutex
	open   bool
	id     int
	state  string
	time   float64
	url    string
	loads  []map[string]any
	styles []any
}

func newFakeTV(t *testing.T) (*fakeTV, string) {
	s := httptest.NewTLSServer(nil) // for its certificate
	cert := s.TLS.Certificates
	s.Close()
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: cert})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	tv := &fakeTV{state: "IDLE"}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go tv.serve(c)
		}
	}()
	return tv, l.Addr().String()
}

func (tv *fakeTV) serve(c net.Conn) {
	defer c.Close()
	for {
		var size [4]byte
		if _, err := io.ReadFull(c, size[:]); err != nil {
			return
		}
		b := make([]byte, binary.BigEndian.Uint32(size[:]))
		if _, err := io.ReadFull(c, b); err != nil {
			return
		}
		f := map[uint64]string{}
		for len(b) > 0 {
			tag, n := binary.Uvarint(b)
			v, k := binary.Uvarint(b[n:])
			if b = b[n+k:]; tag&7 == 2 {
				f[tag>>3], b = string(b[:v]), b[v:]
			}
		}
		var in map[string]any
		json.Unmarshal([]byte(f[6]), &in)
		if out := tv.answer(f[3], in); out != nil {
			out["requestId"] = in["requestId"]
			p, _ := json.Marshal(out)
			b := []byte{8, 0}
			for i, s := range []string{f[3], f[2], f[4]} {
				b = append(binary.AppendUvarint(append(b, byte((i+2)<<3|2)), uint64(len(s))), s...)
			}
			b = append(binary.AppendUvarint(append(b, 40, 0, 6<<3|2), uint64(len(p))), p...)
			c.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...))
		}
	}
}

func (tv *fakeTV) answer(to string, in map[string]any) map[string]any {
	tv.mu.Lock()
	defer tv.mu.Unlock()
	switch in["type"] {
	case "CONNECT", "PONG":
		return nil
	case "PING":
		return map[string]any{"type": "PONG"}
	case "LAUNCH":
		tv.open = true
	case "STOP":
		tv.open, tv.state, tv.url = false, "IDLE", ""
	case "LOAD":
		tv.loads = append(tv.loads, in)
		tv.id++
		tv.time, _ = in["currentTime"].(float64)
		tv.url = in["media"].(map[string]any)["contentId"].(string)
		tv.state = "PAUSED"
		if in["autoplay"] == true {
			tv.state = "PLAYING"
		}
	case "PAUSE":
		tv.state = "PAUSED"
	case "PLAY":
		tv.state = "PLAYING"
	case "EDIT_TRACKS_INFO":
		tv.styles = append(tv.styles, in["textTrackStyle"])
	}
	if to == "receiver-0" {
		apps := []any{}
		if tv.open {
			apps = append(apps, map[string]any{"appId": "CC1AD845", "displayName": "Player", "sessionId": "s", "transportId": "t"})
		}
		return map[string]any{"type": "RECEIVER_STATUS", "status": map[string]any{"applications": apps, "volume": map[string]any{"level": 0.5}}}
	}
	return map[string]any{"type": "MEDIA_STATUS", "status": []any{map[string]any{"mediaSessionId": tv.id, "playerState": tv.state,
		"currentTime": tv.time, "playbackRate": 1, "media": map[string]any{"contentId": tv.url}}}}
}

// loaded is how many movies were loaded, and the last one.
func (tv *fakeTV) loaded() (int, map[string]any) {
	tv.mu.Lock()
	defer tv.mu.Unlock()
	if len(tv.loads) == 0 {
		return 0, nil
	}
	return len(tv.loads), tv.loads[len(tv.loads)-1]
}

// TestPlayer changes what plays on a TV, and looks at what the TV is told.
func TestPlayer(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	tv, addr := newFakeTV(t)
	a := &App{dir: t.TempDir(), cache: t.TempDir(), home: t.TempDir(), fetching: map[string]bool{}}
	a.set.Progress, a.set.Watched, a.set.Seen = map[string]float64{}, map[string]int64{}, map[string]bool{}
	a.set.TV = cast.Device{Name: "Fake", Addr: addr}
	a.player, a.viewers = &player{app: a}, &viewers{app: a, list: map[string]*viewer{}}
	defer a.player.closeLive(nil)
	defer a.player.disconnect()

	m := clip(t, "film.mp4", "-map", "0:v", "-map", "1:a", "-map", "1:a",
		"-c:v", "libx264", "-c:a", "aac", "-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=may")
	srt := filepath.Join(filepath.Dir(m.Path), "film.srt")
	os.WriteFile(srt, []byte("1\n00:00:02,000 --> 00:00:03,000\nhello\n"), 0o600)
	m.RefreshSidecars()
	a.movies = []*media.Movie{m}
	if !m.Direct || len(m.Subs) != 1 || len(m.Sounds) != 2 {
		t.Fatalf("got %+v", m)
	}

	act := func(name string, in map[string]any) {
		t.Helper()
		b, _ := json.Marshal(in)
		r := httptest.NewRequest("POST", "/api/"+name, bytes.NewReader(b))
		r.RemoteAddr = "127.0.0.1:5000"
		r.SetPathValue("action", name)
		w := httptest.NewRecorder()
		if a.action(w, r); w.Code != 200 {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	// expect looks at the last load: how many there were, and whether it plays.
	expect := func(what string, loads int, plays bool) map[string]any {
		t.Helper()
		n, last := tv.loaded()
		if n != loads || last["autoplay"] != plays {
			t.Fatalf("%s: %d loads, and the last one plays: %v", what, n, last["autoplay"])
		}
		return last["media"].(map[string]any)
	}
	vtt := func(media map[string]any) string {
		t.Helper()
		r, err := http.Get(media["tracks"].([]any)[0].(map[string]any)["trackContentId"].(string))
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		return string(b)
	}
	size := func(style any) any { return style.(map[string]any)["fontScale"] }

	act("play", map[string]any{"id": m.ID, "track": srt})
	md := expect("play", 1, true)
	if a.player.state().Direct != true || a.player.state().Sound != m.Sounds[0].Stream {
		t.Errorf("the first sound track needs no converting: %+v", a.player.state())
	}
	if s := vtt(md); !strings.Contains(s, "00:02.000 --> ") || size(md["textTrackStyle"]) != 1.0 {
		t.Errorf("got %q in size %v", s, size(md["textTrackStyle"]))
	}

	act("subsize", map[string]any{"value": 130})
	expect("another size needs no new stream", 1, true)
	if len(tv.styles) != 1 || size(tv.styles[0]) != 1.3 {
		t.Errorf("got the styles %v", tv.styles)
	}

	act("pause", nil)
	act("subtime", map[string]any{"id": m.ID, "track": srt, "value": 1500, "tv": true})
	md = expect("a change during a pause stays paused", 2, false)
	if s := vtt(md); !strings.Contains(s, "00:00:03.500 --> 00:00:04.500") || size(md["textTrackStyle"]) != 1.3 {
		t.Errorf("got %q in size %v", s, size(md["textTrackStyle"]))
	}
	if s := a.player.state(); s.SubMS != 1500 || s.State != "PAUSED" {
		t.Errorf("got %+v", s)
	}

	act("sound", map[string]any{"id": m.ID, "value": m.Sounds[1].Stream, "tv": true})
	expect("another sound track during a pause", 3, false)
	if s := a.player.state(); s.Sound != m.Sounds[1].Stream || s.Direct || a.set.SoundLang != "may" {
		t.Errorf("the second track has to be converted: %+v", s)
	}
	act("sound", map[string]any{"id": m.ID, "value": m.Sounds[1].Stream, "tv": true})
	expect("the same track again changes nothing", 3, false)

	act("resume", nil)
	act("subtitle", map[string]any{"track": ""})
	expect("a change while it plays goes on playing", 4, true)
	act("subtime", map[string]any{"id": m.ID, "track": srt, "value": 0, "tv": true})
	expect("subtitles that are off need no new stream", 4, true)
	if len(a.set.SubMS) != 0 {
		t.Errorf("got %v", a.set.SubMS)
	}
	act("stop", nil)
	act("play", map[string]any{"id": m.ID})
	expect("play", 5, true)
	if s := a.player.state(); s.Sound != m.Sounds[1].Stream {
		t.Errorf("the sound track is remembered: %+v", s)
	}

	// The same in a browser.
	o, err := a.viewers.open(context.Background(), m, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	defer a.viewers.closeAll()
	if x := a.viewers.get(o.Key); x.live == nil || x.movie.Sound != 1 || o.Subs[0].Track != srt {
		t.Errorf("got %+v and %+v", x, o)
	}
}

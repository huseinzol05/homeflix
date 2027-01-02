package cast

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

const (
	mediaReceiver = "CC1AD845" // Google's Default Media Receiver
	senderID      = "sender-homeflix"
	receiverID    = "receiver-0"
)

// ErrClosed means the connection to the TV has ended.
var ErrClosed = errors.New("cast: connection closed")

// Media is what to play.
type Media struct {
	URL         string
	ContentType string
	Title       string
	Image       string
	Duration    float64
	Start       float64
	Paused      bool // wait for Play after loading
	Subtitles   []Subtitle
	// SubtitleScale is their size; 0 and 1 are normal.
	SubtitleScale float64
	// HLSVideoFormat is "fmp4" for HLS streams with fMP4 segments.
	HLSVideoFormat string
}

// Subtitle is a WebVTT track.
type Subtitle struct {
	URL, Name, Language string
}

// Status is the player's state.
type Status struct {
	State      string  `json:"state"` // IDLE, BUFFERING, PLAYING, PAUSED
	IdleReason string  `json:"idleReason,omitempty"`
	URL        string  `json:"-"`
	Time       float64 `json:"time"`
	Duration   float64 `json:"duration"`
	Volume     float64 `json:"volume"`
	Muted      bool    `json:"muted"`
	App        string  `json:"app"`
	Rate       float64 `json:"rate"`
	Standby    bool    `json:"standby"` // the screen is off
}

// Client is one connection to a Cast device.
type Client struct {
	conn net.Conn
	wmu  sync.Mutex

	mu        sync.Mutex
	nextID    int
	waiting   map[int]chan json.RawMessage
	connected map[string]bool
	transport string
	session   string
	mediaID   int
	status    Status
	statusAt  time.Time
	err       error
	done      chan struct{}
}

// Dial connects to a Cast device, for example "192.168.1.20:8009".
func Dial(ctx context.Context, addr string) (*Client, error) {
	conn, err := dial(addr)
	if err != nil {
		return nil, err
	}
	c := &Client{conn: conn, waiting: map[int]chan json.RawMessage{}, connected: map[string]bool{}, done: make(chan struct{})}
	go c.read()
	go c.heartbeat()
	if err := c.connect(receiverID); err != nil {
		c.Close()
		return nil, err
	}
	if _, err := c.receiverStatus(ctx); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// Close ends the connection. The TV keeps playing.
func (c *Client) Close() error { c.fail(ErrClosed); return nil }

// Done is closed when the connection ends.
func (c *Client) Done() <-chan struct{} { return c.done }

func (c *Client) fail(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return
	}
	c.err = err
	c.conn.Close()
	close(c.done)
}

func (c *Client) send(dest, ns string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := writeMessage(c.conn, message{senderID, dest, ns, string(b)}); err != nil {
		c.fail(err)
		return err
	}
	return nil
}

func (c *Client) connect(dest string) error {
	c.mu.Lock()
	known := c.connected[dest]
	c.connected[dest] = true
	c.mu.Unlock()
	if known {
		return nil
	}
	return c.send(dest, nsConnection, map[string]any{"type": "CONNECT", "origin": map[string]any{}})
}

func (c *Client) heartbeat() {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
			c.send(receiverID, nsHeartbeat, map[string]string{"type": "PING"})
		}
	}
}

func (c *Client) read() {
	r := bufio.NewReader(c.conn)
	for {
		// The TV answers a ping every 5 seconds, so silence means it is gone.
		c.conn.SetReadDeadline(time.Now().Add(20 * time.Second))
		m, err := readMessage(r)
		if err != nil {
			c.fail(err)
			return
		}
		var head struct {
			Type      string `json:"type"`
			RequestID int    `json:"requestId"`
		}
		if json.Unmarshal([]byte(m.payload), &head) != nil {
			continue
		}
		raw := json.RawMessage(m.payload)
		switch head.Type {
		case "PING":
			c.send(m.source, nsHeartbeat, map[string]string{"type": "PONG"})
			continue
		case "CLOSE":
			c.mu.Lock()
			delete(c.connected, m.source)
			if m.source == c.transport {
				c.transport, c.session = "", ""
				c.clearMedia()
			}
			c.mu.Unlock()
		case "RECEIVER_STATUS":
			c.onReceiverStatus(raw)
		case "MEDIA_STATUS":
			c.onMediaStatus(m.source, raw)
		}
		c.mu.Lock()
		if ch := c.waiting[head.RequestID]; ch != nil {
			select {
			case ch <- raw:
			default:
			}
		}
		c.mu.Unlock()
	}
}

// request sends v and returns the first answer that accept takes.
func (c *Client) request(ctx context.Context, dest, ns string, v map[string]any, accept func(typ string, raw json.RawMessage) (bool, error)) error {
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return c.err
	}
	c.nextID++
	id := c.nextID
	ch := make(chan json.RawMessage, 16)
	c.waiting[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.waiting, id)
		c.mu.Unlock()
	}()
	v["requestId"] = id
	if err := c.send(dest, ns, v); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("the TV did not answer %v: %w", v["type"], ctx.Err())
		case <-c.done:
			return ErrClosed
		case raw := <-ch:
			var head struct {
				Type   string `json:"type"`
				Reason string `json:"reason"`
			}
			json.Unmarshal(raw, &head)
			switch head.Type {
			case "LOAD_FAILED", "LOAD_CANCELLED", "LAUNCH_ERROR", "INVALID_REQUEST", "INVALID_PLAYER_STATE", "ERROR":
				return &Error{Type: head.Type, Reason: head.Reason, Raw: string(raw)}
			}
			ok, err := accept(head.Type, raw)
			if ok || err != nil {
				return err
			}
		}
	}
}

// Error is a refusal by the TV.
type Error struct{ Type, Reason, Raw string }

func (e *Error) Error() string {
	if e.Reason != "" {
		return "the TV answered " + e.Type + " (" + e.Reason + ")"
	}
	return "the TV answered " + e.Type
}

type receiverStatus struct {
	Status struct {
		Standby      bool `json:"isStandBy"`
		Applications []struct {
			AppID       string `json:"appId"`
			DisplayName string `json:"displayName"`
			SessionID   string `json:"sessionId"`
			TransportID string `json:"transportId"`
		} `json:"applications"`
		Volume struct {
			Level float64 `json:"level"`
			Muted bool    `json:"muted"`
		} `json:"volume"`
	} `json:"status"`
}

func (c *Client) onReceiverStatus(raw json.RawMessage) {
	var s receiverStatus
	if json.Unmarshal(raw, &s) != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status.Volume, c.status.Muted = s.Status.Volume.Level, s.Status.Volume.Muted
	c.status.Standby = s.Status.Standby
	c.status.App = ""
	transport, session := "", ""
	for _, a := range s.Status.Applications {
		c.status.App = a.DisplayName
		if a.AppID == mediaReceiver {
			transport, session = a.TransportID, a.SessionID
		}
	}
	if transport != c.transport {
		c.transport, c.session = transport, session
		c.clearMedia()
	}
}

// clearMedia forgets the last player's state. c.mu must be held.
func (c *Client) clearMedia() {
	c.mediaID = 0
	c.status.State, c.status.IdleReason, c.status.URL, c.status.Time, c.status.Duration = "IDLE", "", "", 0, 0
}

func (c *Client) onMediaStatus(source string, raw json.RawMessage) {
	var s struct {
		Status []struct {
			ID          int     `json:"mediaSessionId"`
			State       string  `json:"playerState"`
			IdleReason  string  `json:"idleReason"`
			CurrentTime float64 `json:"currentTime"`
			Rate        float64 `json:"playbackRate"`
			Media       *struct {
				ContentID string  `json:"contentId"`
				Duration  float64 `json:"duration"`
			} `json:"media"`
		} `json:"status"`
	}
	if json.Unmarshal(raw, &s) != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if source != c.transport {
		return
	}
	if len(s.Status) == 0 {
		c.clearMedia()
		return
	}
	m := s.Status[0]
	if m.ID < c.mediaID {
		return // the end of the stream before this one
	}
	c.mediaID = m.ID
	c.status.State, c.status.IdleReason, c.status.Time = m.State, m.IdleReason, m.CurrentTime
	c.status.Rate = m.Rate
	c.statusAt = time.Now()
	if m.Media != nil {
		c.status.URL = m.Media.ContentID
		if m.Media.Duration > 0 {
			c.status.Duration = m.Media.Duration
		}
	}
}

func (c *Client) receiverStatus(ctx context.Context) (Status, error) {
	err := c.request(ctx, receiverID, nsReceiver, map[string]any{"type": "GET_STATUS"}, func(t string, _ json.RawMessage) (bool, error) {
		return t == "RECEIVER_STATUS", nil
	})
	return c.Status(), err
}

// Status returns the last known state, with the time moved on while playing.
func (c *Client) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.status
	if s.State == "" {
		s.State = "IDLE"
	}
	if s.State == "PLAYING" {
		s.Time += time.Since(c.statusAt).Seconds() * max(s.Rate, 0.1)
		if s.Duration > 0 && s.Time > s.Duration {
			s.Time = s.Duration
		}
	}
	return s
}

// launch opens the media receiver. The first start can take the TV over 10 seconds.
func (c *Client) launch(ctx context.Context) (string, error) {
	c.mu.Lock()
	t := c.transport
	c.mu.Unlock()
	// Right after the player was closed the TV answers LAUNCH_ERROR for a moment.
	for try := 0; t == ""; try++ {
		err := c.request(ctx, receiverID, nsReceiver, map[string]any{"type": "LAUNCH", "appId": mediaReceiver}, func(typ string, _ json.RawMessage) (bool, error) {
			c.mu.Lock()
			defer c.mu.Unlock()
			t = c.transport
			return t != "", nil
		})
		if err == nil {
			break
		}
		var refused *Error
		if !errors.As(err, &refused) || try == 5 {
			return "", err
		}
		select {
		case <-time.After(1500 * time.Millisecond):
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return t, c.connect(t)
}

func subtitleStyle(scale float64) map[string]any {
	if scale <= 0 {
		scale = 1
	}
	return map[string]any{"backgroundColor": "#00000000", "foregroundColor": "#FFFFFFFF",
		"edgeType": "OUTLINE", "edgeColor": "#000000FF", "fontScale": scale}
}

// Load plays m and returns once the TV has accepted or refused it.
func (c *Client) Load(ctx context.Context, m Media) error {
	dest, err := c.launch(ctx)
	if err != nil {
		return err
	}
	meta := map[string]any{"metadataType": 0, "title": m.Title}
	if m.Image != "" {
		meta["images"] = []map[string]string{{"url": m.Image}}
	}
	media := map[string]any{"contentId": m.URL, "contentType": m.ContentType, "streamType": "BUFFERED", "metadata": meta}
	if m.Duration > 0 {
		media["duration"] = m.Duration
	}
	if m.HLSVideoFormat != "" {
		media["hlsVideoSegmentFormat"] = m.HLSVideoFormat
		media["hlsSegmentFormat"] = m.HLSVideoFormat
	}
	active := []int{}
	if len(m.Subtitles) > 0 {
		tracks := []map[string]any{}
		for i, s := range m.Subtitles {
			tracks = append(tracks, map[string]any{"trackId": i + 1, "type": "TEXT", "subtype": "SUBTITLES",
				"trackContentId": s.URL, "trackContentType": "text/vtt", "name": s.Name, "language": s.Language})
		}
		media["tracks"] = tracks
		media["textTrackStyle"] = subtitleStyle(m.SubtitleScale)
		active = append(active, 1)
	}
	c.mu.Lock()
	c.status.Duration = m.Duration
	c.mu.Unlock()
	return c.request(ctx, dest, nsMedia, map[string]any{"type": "LOAD", "media": media, "autoplay": !m.Paused,
		"currentTime": m.Start, "activeTrackIds": active}, func(t string, _ json.RawMessage) (bool, error) {
		if t != "MEDIA_STATUS" {
			return false, nil
		}
		s := c.Status()
		if s.State == "IDLE" && s.IdleReason == "ERROR" {
			return false, &Error{Type: "LOAD_FAILED"}
		}
		return s.URL == m.URL && s.State != "IDLE", nil
	})
}

func (c *Client) media(ctx context.Context, v map[string]any) error {
	c.mu.Lock()
	dest, id := c.transport, c.mediaID
	c.mu.Unlock()
	if dest == "" || id == 0 {
		return errors.New("nothing is playing")
	}
	v["mediaSessionId"] = id
	return c.request(ctx, dest, nsMedia, v, func(t string, _ json.RawMessage) (bool, error) { return t == "MEDIA_STATUS", nil })
}

func (c *Client) Play(ctx context.Context) error { return c.media(ctx, map[string]any{"type": "PLAY"}) }
func (c *Client) Pause(ctx context.Context) error {
	return c.media(ctx, map[string]any{"type": "PAUSE"})
}
func (c *Client) Seek(ctx context.Context, seconds float64) error {
	return c.media(ctx, map[string]any{"type": "SEEK", "currentTime": seconds})
}

// Rate sets the playback speed, 0.5 to 2.
func (c *Client) Rate(ctx context.Context, rate float64) error {
	return c.media(ctx, map[string]any{"type": "SET_PLAYBACK_RATE", "playbackRate": rate})
}

// Tracks turns subtitle tracks on, by number from 1; none turns them off.
func (c *Client) Tracks(ctx context.Context, ids ...int) error {
	if ids == nil {
		ids = []int{}
	}
	return c.media(ctx, map[string]any{"type": "EDIT_TRACKS_INFO", "activeTrackIds": ids})
}

// SubtitleScale changes the size of the subtitles; 1 is normal.
func (c *Client) SubtitleScale(ctx context.Context, scale float64) error {
	return c.media(ctx, map[string]any{"type": "EDIT_TRACKS_INFO", "textTrackStyle": subtitleStyle(scale)})
}

// Refresh asks the player for its current state.
func (c *Client) Refresh(ctx context.Context) error {
	c.mu.Lock()
	dest := c.transport
	c.mu.Unlock()
	if dest == "" {
		_, err := c.receiverStatus(ctx)
		return err
	}
	if err := c.connect(dest); err != nil {
		return err
	}
	return c.request(ctx, dest, nsMedia, map[string]any{"type": "GET_STATUS"}, func(t string, _ json.RawMessage) (bool, error) { return t == "MEDIA_STATUS", nil })
}

// Stop closes the player on the TV.
func (c *Client) Stop(ctx context.Context) error {
	c.mu.Lock()
	session := c.session
	c.mu.Unlock()
	if session == "" {
		return nil
	}
	return c.request(ctx, receiverID, nsReceiver, map[string]any{"type": "STOP", "sessionId": session}, func(string, json.RawMessage) (bool, error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.session != session, nil
	})
}

// TurnOn lights the screen of a TV in standby, by opening the media receiver on
// it for a moment.
func (c *Client) TurnOn(ctx context.Context) error {
	if _, err := c.launch(ctx); err != nil {
		return err
	}
	for range 20 {
		if err := c.Refresh(ctx); err != nil {
			return err
		}
		if !c.Status().Standby {
			return c.Stop(ctx)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return errors.New("the TV did not switch on")
}

// SetVolume sets the volume, 0 to 1.
func (c *Client) SetVolume(ctx context.Context, level float64) error {
	return c.request(ctx, receiverID, nsReceiver, map[string]any{"type": "SET_VOLUME", "volume": map[string]any{"level": min(max(level, 0), 1)}},
		func(t string, _ json.RawMessage) (bool, error) { return t == "RECEIVER_STATUS", nil })
}

// Position asks the player for its clock and returns the answer as it came.
func (c *Client) Position(ctx context.Context) (seconds float64, state string, err error) {
	if err := c.Refresh(ctx); err != nil {
		return 0, "", err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status.Time, c.status.State, nil
}

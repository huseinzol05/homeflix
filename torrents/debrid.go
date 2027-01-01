package torrents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Real-Debrid fetches a torrent on its own servers, and the files come from
// there over HTTPS. This computer never talks to the torrent's other users.

// openApp is the client ID Real-Debrid publishes for open source apps.
const openApp = "X245A4XAIBGVM"

// Account is what the page shows about Real-Debrid.
type Account struct {
	Connected bool   `json:"connected"`
	User      string `json:"user"`
	Until     string `json:"until"` // the day premium ends
	Code      string `json:"code"`  // to type at URL while signing in
	URL       string `json:"url"`
	Error     string `json:"error"`
}

type keys struct {
	ID      string    `json:"client_id"`
	Secret  string    `json:"client_secret"`
	Access  string    `json:"access_token"`
	Refresh string    `json:"refresh_token"`
	Expires time.Time `json:"expires"`
	User    string    `json:"user"`
	Until   string    `json:"until"`
}

type debrid struct {
	path        string // where the keys are kept
	api, oauth  string
	poll, retry time.Duration
	http        *http.Client
	timeout     time.Duration

	renewing sync.Mutex

	mu      sync.Mutex
	keys    *keys
	signing context.CancelFunc
	attempt int
	account Account
}

func newDebrid(path string) *debrid {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 40 * time.Second
	d := &debrid{timeout: time.Minute, path: path, api: "https://api.real-debrid.com/rest/1.0", oauth: "https://api.real-debrid.com/oauth/v2",
		poll: 5 * time.Second, retry: 10 * time.Second, http: &http.Client{Transport: t}}
	if b, err := os.ReadFile(path); err == nil {
		k := &keys{}
		if err := json.Unmarshal(b, k); err == nil && k.Refresh != "" {
			d.keys = k
		}
	}
	return d
}

func (d *debrid) state() Account {
	d.mu.Lock()
	defer d.mu.Unlock()
	a := d.account
	if d.keys != nil {
		a.Connected, a.User, a.Until = true, d.keys.User, d.keys.Until
	}
	return a
}

// apiError is an answer that says no. Trying again only helps if it is temporary.
type apiError struct {
	status, code int
	text         string
}

func (e *apiError) Error() string {
	switch e.code {
	case 8:
		return "Real-Debrid no longer accepts the sign-in. Connect it again"
	case 9, 20:
		return "Real-Debrid needs a premium account for this"
	case 14, 15:
		return "the Real-Debrid account is locked or not activated"
	case 21:
		return "Real-Debrid is already busy with as many torrents as your account allows"
	case 23, 36:
		return "the Real-Debrid traffic limit is reached for now"
	case 29:
		return "this torrent is too big for Real-Debrid"
	case 35:
		return "Real-Debrid does not allow this torrent"
	}
	if e.text != "" {
		return "Real-Debrid says: " + strings.ReplaceAll(e.text, "_", " ")
	}
	return fmt.Sprintf("Real-Debrid answered with error %d", e.status)
}

func (e *apiError) temporary() bool {
	return e.status == 429 || e.status >= 500 && e.code <= 0 || e.code == 5 || e.code == 25 || e.code == 34
}

func (d *debrid) do(req *http.Request, out any) error {
	ctx, cancel := context.WithTimeout(req.Context(), d.timeout)
	defer cancel()
	r, err := d.http.Do(req.WithContext(ctx))
	if err != nil {
		// The address may hold a secret, so only the cause is kept.
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err
		}
		return err
	}
	defer r.Body.Close()
	b, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		return err
	}
	if r.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
			Code  int    `json:"error_code"`
		}
		json.Unmarshal(b, &e)
		if strings.ContainsAny(e.Error, "/:?&=") {
			e.Error = ""
		}
		return &apiError{r.StatusCode, e.Code, e.Error}
	}
	if out == nil || len(b) == 0 {
		return nil
	}
	return json.Unmarshal(b, out)
}

// signIn asks for a code for the user to type at Real-Debrid's own site, then
// waits in the background until that is done.
func (d *debrid) signIn(ctx context.Context) error {
	var c struct {
		Device   string `json:"device_code"`
		User     string `json:"user_code"`
		Interval int    `json:"interval"`
		Expires  int    `json:"expires_in"`
		URL      string `json:"verification_url"`
		Direct   string `json:"direct_verification_url"` // has the code in it
	}
	req, err := http.NewRequestWithContext(ctx, "GET", d.oauth+"/device/code?new_credentials=yes&client_id="+openApp, nil)
	if err != nil {
		return err
	}
	if err := d.do(req, &c); err != nil {
		return fmt.Errorf("could not reach Real-Debrid: %w", err)
	}
	if strings.HasPrefix(c.Direct, "https://real-debrid.com/") {
		c.URL = c.Direct
	}
	if !strings.HasPrefix(c.URL, "https://real-debrid.com/") {
		return errors.New("Real-Debrid gave an address that is not its own")
	}
	d.mu.Lock()
	if d.signing != nil {
		d.signing()
	}
	wait, cancel := context.WithTimeout(context.Background(), time.Duration(max(c.Expires, 60))*time.Second)
	d.attempt++
	n := d.attempt
	d.signing, d.account = cancel, Account{Code: c.User, URL: c.URL}
	d.mu.Unlock()
	go func() {
		defer cancel()
		k, err := d.await(wait, c.Device, max(time.Duration(c.Interval)*time.Second, d.poll))
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.attempt != n { // cancelled, or a newer sign-in
			return
		}
		d.account, d.signing = Account{}, nil
		if err == nil {
			err = d.keep(k)
		}
		if err != nil {
			d.account.Error = err.Error()
		}
	}()
	return nil
}

func (d *debrid) await(ctx context.Context, device string, every time.Duration) (*keys, error) {
	k := &keys{}
	for k.Secret == "" {
		select {
		case <-ctx.Done():
			return nil, errors.New("the code was not used in time")
		case <-time.After(every):
		}
		req, err := http.NewRequestWithContext(ctx, "GET", d.oauth+"/device/credentials?client_id="+openApp+"&code="+url.QueryEscape(device), nil)
		if err != nil {
			return nil, err
		}
		if err := d.do(req, k); err != nil {
			k = &keys{} // not allowed yet
		}
	}
	if err := d.token(ctx, k, device); err != nil {
		return nil, err
	}
	var u struct {
		Name  string `json:"username"`
		Type  string `json:"type"`
		Until string `json:"expiration"`
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", d.api+"/user", nil)
	req.Header.Set("Authorization", "Bearer "+k.Access)
	if err := d.do(req, &u); err != nil {
		return nil, err
	}
	if k.User = u.Name; u.Type == "premium" && len(u.Until) >= 10 {
		k.Until = u.Until[:10]
	}
	return k, nil
}

// token fills in the access token. code is the device code or the refresh token.
func (d *debrid) token(ctx context.Context, k *keys, code string) error {
	form := url.Values{"client_id": {k.ID}, "client_secret": {k.Secret}, "code": {code}, "grant_type": {"http://oauth.net/grant_type/device/1.0"}}
	req, err := http.NewRequestWithContext(ctx, "POST", d.oauth+"/token", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var t struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		Expires int    `json:"expires_in"`
	}
	if err := d.do(req, &t); err != nil {
		return err
	}
	if t.Access == "" || t.Refresh == "" {
		return errors.New("Real-Debrid did not complete the sign-in")
	}
	k.Access, k.Refresh, k.Expires = t.Access, t.Refresh, time.Now().Add(time.Duration(t.Expires)*time.Second)
	return nil
}

// keep saves the keys for this user of the Mac only. d.mu must be held.
func (d *debrid) keep(k *keys) error {
	b, _ := json.Marshal(k)
	tmp := d.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, d.path); err != nil {
		return err
	}
	d.keys = k
	return nil
}

// signOut forgets the account, also a sign-in that is under way.
func (d *debrid) signOut() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.signing != nil {
		d.signing()
	}
	d.attempt++
	d.signing, d.keys, d.account = nil, nil, Account{}
	os.Remove(d.path)
}

func (d *debrid) access(ctx context.Context, stale string) (string, error) {
	d.renewing.Lock()
	defer d.renewing.Unlock()
	d.mu.Lock()
	old := d.keys
	d.mu.Unlock()
	if old == nil {
		return "", errors.New("Real-Debrid is not connected")
	}
	if old.Access != stale && time.Until(old.Expires) > time.Minute {
		return old.Access, nil
	}
	k := *old
	if err := d.token(ctx, &k, k.Refresh); err != nil {
		return "", err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.keys != old {
		return "", errors.New("Real-Debrid is not connected")
	}
	return k.Access, d.keep(&k)
}

func (d *debrid) call(ctx context.Context, method, at string, body []byte, out any) error {
	stale := ""
	for try := 0; ; try++ {
		token, err := d.access(ctx, stale)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, method, d.api+at, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if method == "POST" {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		err = d.do(req, out)
		var e *apiError
		if try == 0 && errors.As(err, &e) && e.status == 401 {
			stale = token
			continue
		}
		return err
	}
}

func (d *debrid) form(ctx context.Context, at string, out any, kv ...string) error {
	v := url.Values{}
	for i := 0; i < len(kv); i += 2 {
		v.Set(kv[i], kv[i+1])
	}
	return d.call(ctx, "POST", at, []byte(v.Encode()), out)
}

type remoteTorrent struct {
	Name     string  `json:"filename"`
	Status   string  `json:"status"`
	Progress float64 `json:"progress"`
	Speed    float64 `json:"speed"`
	Files    []struct {
		ID       int    `json:"id"`
		Path     string `json:"path"`
		Bytes    int64  `json:"bytes"`
		Selected int    `json:"selected"`
	} `json:"files"`
	Links []string `json:"links"`
}

// permanent marks errors that trying again cannot fix.
type permanent struct{ error }

// viaDebrid runs one download until it is done, fails, or ctx ends.
func (m *Manager) viaDebrid(ctx context.Context, i *Item) bool {
	for fails := 0; ; fails++ {
		before := m.have(i)
		err := m.fetch(ctx, i)
		if err == nil {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		if m.have(i) > before {
			fails = 0
		}
		var p permanent
		var e *apiError
		if errors.As(err, &p) || errors.As(err, &e) && (!e.temporary() || fails >= 20) {
			m.mu.Lock()
			defer m.mu.Unlock()
			if ctx.Err() != nil {
				return false
			}
			i.cancel()
			i.cancel, i.opened, i.Speed, i.Note = nil, false, 0, ""

			i.Paused, i.Error = true, err.Error()
			m.save()
			return false
		}
		log.Printf("%s: %v; trying again", i.ID, err)
		m.set(ctx, func() { i.Note = "Trying again, as " + err.Error() })
		if !sleep(ctx, m.debrid.retry*time.Duration(min(fails+1, 20))) {
			return false
		}
	}
}

func sleep(ctx context.Context, t time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(t):
		return true
	}
}

func (m *Manager) have(i *Item) int64 { m.mu.Lock(); defer m.mu.Unlock(); return i.Have }

// set changes i, unless it was stopped in the meantime.
func (m *Manager) set(ctx context.Context, f func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ctx.Err() == nil {
		f()
	}
}

func (m *Manager) fetch(ctx context.Context, i *Item) error {
	d := m.debrid
	m.mu.Lock()
	id, magnet := i.Remote, i.Magnet
	m.mu.Unlock()
	if id != "" {
		err := d.call(ctx, "GET", "/torrents/info/"+url.PathEscape(id), nil, &remoteTorrent{})
		var e *apiError
		if errors.As(err, &e) && e.status == 404 {
			id = "" // deleted on their site
		} else if err != nil {
			return err
		}
	}
	if id == "" {
		var made struct {
			ID string `json:"id"`
		}
		var err error
		if magnet != "" {
			err = d.form(ctx, "/torrents/addMagnet", &made, "magnet", magnet)
		} else {
			var b []byte
			if b, err = os.ReadFile(m.torrentPath(i.ID)); err != nil {
				return permanent{err}
			}
			err = d.call(ctx, "PUT", "/torrents/addTorrent", b, &made)
		}
		if err != nil {
			return err
		}
		if id = made.ID; id == "" {
			return errors.New("Real-Debrid did not take the torrent")
		}
		m.set(ctx, func() { i.Remote = id; m.save() })
	}

	var t remoteTorrent
	for t.Status != "downloaded" {
		t = remoteTorrent{}
		if err := d.call(ctx, "GET", "/torrents/info/"+url.PathEscape(id), nil, &t); err != nil {
			return err
		}
		note := "Real-Debrid is getting it"
		switch t.Status {
		case "downloaded":
			continue
		case "magnet_error", "error", "virus", "dead":
			m.set(ctx, func() { i.Remote = "" })
			d.call(ctx, "DELETE", "/torrents/delete/"+url.PathEscape(id), nil, nil)
			return permanent{map[string]error{
				"magnet_error": errors.New("Real-Debrid could not read the magnet link"),
				"error":        errors.New("Real-Debrid could not get this torrent"),
				"virus":        errors.New("Real-Debrid found a virus in this torrent"),
				"dead":         errors.New("nobody is sharing this torrent any more"),
			}[t.Status]}
		case "waiting_files_selection":
			ids := []string{}
			for _, f := range t.Files {
				if m.wantFile(f.Path) {
					ids = append(ids, strconv.Itoa(f.ID))
				}
			}
			if len(ids) == 0 {
				return permanent{errors.New("there is no video in this torrent")}
			}
			if err := d.form(ctx, "/torrents/selectFiles/"+url.PathEscape(id), nil, "files", strings.Join(ids, ",")); err != nil {
				return err
			}
		case "magnet_conversion":
			note = "Real-Debrid is reading the magnet link"
		case "queued":
			note = "Waiting in line at Real-Debrid"
		default:
			note = fmt.Sprintf("Real-Debrid is getting it, %.0f%%", t.Progress)
		}
		m.set(ctx, func() {
			if t.Progress > i.remoteProgress {
				i.progress = time.Now()
				i.remoteProgress = t.Progress
			}
			if i.Note = note; t.Name != "" {
				i.Name = t.Name
			}
		})
		if !sleep(ctx, d.poll) {
			return ctx.Err()
		}
	}
	return m.copyDown(ctx, i, &t)
}

// A link's position alone cannot identify the episode it contains.
type identity struct {
	name string
	size int64
}

func (m *Manager) copyDown(ctx context.Context, i *Item, t *remoteTorrent) error {
	root, err := os.OpenRoot(i.staging())
	if err != nil {
		return permanent{err}
	}
	defer root.Close()
	paths := map[string]bool{}
	pending := map[identity]output{}
	files := []output{}
	var have, size int64
	for _, f := range t.Files {
		if f.Selected == 0 {
			continue
		}
		rel, err := place(t.Name, f.Path, len(t.Files) == 1)
		if err != nil {
			return permanent{err}
		}
		if !m.wantFile(rel) || f.Bytes < 0 || strings.HasPrefix(rel, ".") {
			return permanent{errors.New("unexpected file selected at Real-Debrid")}
		}
		if paths[strings.ToLower(rel)] {
			return permanent{errors.New("multiple files have the same destination")}
		}
		paths[strings.ToLower(rel)] = true
		key := identity{filepath.Base(rel), f.Bytes}
		if _, ok := pending[key]; ok {
			return permanent{errors.New("two selected files have the same name and size")}
		}
		p := output{rel, f.Bytes}
		pending[key] = p
		files = append(files, p)
		size += p.size
		if st, err := root.Lstat(rel); err == nil && st.Size() <= p.size {
			have += st.Size()
		}
	}
	if len(files) == 0 || len(files) != len(t.Links) {
		return permanent{errors.New("Real-Debrid packed this torrent in a way Homeflix cannot read")}
	}
	var room error
	m.set(ctx, func() {
		i.Name, i.Size, i.Have, i.Note, i.opened = t.Name, size, have, "", true
		i.last = have
		room = m.room(i)
		m.save()
	})
	if room != nil {
		return permanent{room}
	}
	for _, link := range t.Links {
		var l struct {
			Name string `json:"filename"`
			Size int64  `json:"filesize"`
			URL  string `json:"download"`
		}
		if err := m.debrid.form(ctx, "/unrestrict/link", &l, "link", link); err != nil {
			return err
		}
		key := identity{filepath.Base(l.Name), l.Size}
		p, ok := pending[key]
		if !ok {
			return permanent{errors.New("Real-Debrid sent a different file than the one in the torrent")}
		}
		delete(pending, key)
		if err := m.copyFile(ctx, i, root, p, l.URL); err != nil {
			return err
		}
	}
	// Pause or removal must see either a pending job or a published one.
	m.mu.Lock()
	defer m.mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := i.publish(files); err != nil {
		return permanent{err}
	}
	i.cancel()
	i.cancel, i.opened, i.Speed, i.Note = nil, false, 0, ""
	m.complete(i)
	return nil
}

// place is where a file goes below the download folder.
func place(name, file string, single bool) (string, error) {
	rel := strings.TrimPrefix(path.Clean("/"+file), "/")
	if !single {
		rel = path.Join(strings.ReplaceAll(name, "/", "-"), rel)
	}
	if rel = filepath.FromSlash(rel); !filepath.IsLocal(rel) || strings.ContainsRune(rel, 0) || name == ".." {
		return "", errors.New("this torrent has unsafe file names")
	}
	return rel, nil
}

func (m *Manager) copyFile(ctx context.Context, i *Item, root *os.Root, p output, address string) error {
	if err := root.MkdirAll(filepath.Dir(p.path), 0o755); err != nil {
		return permanent{err}
	}
	f, err := root.OpenFile(p.path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return permanent{err}
	}
	defer f.Close()
	at, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return permanent{err}
	}
	if at > p.size {
		return permanent{errors.New("staged file exceeds its expected size")}
	}
	if at < p.size {
		ctx, stop := context.WithCancel(ctx)
		defer stop()
		req, err := http.NewRequestWithContext(ctx, "GET", address, nil)
		if err != nil {
			return errors.New("invalid download address")
		}
		if at > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", at))
		}
		r, err := m.debrid.http.Do(req)
		if err != nil {
			return errors.New("could not reach the download server")
		}
		defer r.Body.Close()
		switch {
		case r.StatusCode == 200:
			m.set(ctx, func() { i.Have -= at })
			at = 0
		case r.StatusCode == 206 && strings.HasPrefix(r.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", at)):
		default:
			return fmt.Errorf("the download answered with HTTP %d", r.StatusCode)
		}
		if err := f.Truncate(at); err != nil {
			return permanent{err}
		}
		if _, err := f.Seek(at, io.SeekStart); err != nil {
			return permanent{err}
		}
		// A connection that went silent is given up and made again.
		quiet := time.AfterFunc(time.Minute, stop)
		defer quiet.Stop()
		buf := make([]byte, 256<<10)
		for at < p.size {
			n, err := r.Body.Read(buf)
			if int64(n) > p.size-at {
				return errors.New("the download is longer than the file")
			}
			if n > 0 {
				quiet.Reset(time.Minute)
				if _, err := f.Write(buf[:n]); err != nil {
					return permanent{fmt.Errorf("could not write to the disk: %w", err)}
				}
				at += int64(n)
				m.set(ctx, func() { i.Have += int64(n) })
				if err := m.down.WaitN(ctx, n); err != nil {
					return err
				}
			}
			if err != nil && at < p.size {
				return errors.New("the download stopped early")
			}
		}
	}
	if err := f.Close(); err != nil {
		return permanent{err}
	}
	return nil
}

// Package gdrive reads movies from Google Drive through rclone, which holds the
// sign-in (read-only) and serves the files to this computer.
package gdrive

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Prefix marks a path in Drive. Local paths start with a slash.
const Prefix = "drive:"

// IsPath reports whether p is in Drive.
func IsPath(p string) bool { return strings.HasPrefix(p, Prefix) }

// Drive is one Google account.
type Drive struct {
	conf string

	mu      sync.Mutex
	cmd     *exec.Cmd
	exited  chan struct{}
	base    *url.URL
	signin  *attempt // the sign-in under way
	account int      // goes up when the account changes
	lastErr string
}

type attempt struct{ cancel context.CancelFunc }

// New keeps the sign-in in the file conf, away from rclone's own settings.
func New(conf string) *Drive { return &Drive{conf: conf} }

// State is what the page shows.
type State struct {
	Available bool   `json:"available"` // rclone is installed
	Connected bool   `json:"connected"`
	SigningIn bool   `json:"signingIn"`
	Error     string `json:"error"`
}

func (d *Drive) State() State {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, err := exec.LookPath("rclone")
	return State{Available: err == nil, Connected: d.connected(), SigningIn: d.signin != nil, Error: d.lastErr}
}

// Connected reports whether someone has signed in.
func (d *Drive) Connected() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.connected()
}

// Account changes with every sign-in and sign-out, so that work started for one
// account is not kept for the next.
func (d *Drive) Account() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.account
}

// Report keeps the last problem for the page; nil clears it.
func (d *Drive) Report(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lastErr = ""
	if err != nil {
		d.lastErr = err.Error()
	}
}

func (d *Drive) connected() bool {
	if d.signin != nil {
		return false
	}
	b, err := os.ReadFile(d.conf)
	return err == nil && bytes.Contains(b, []byte("[drive]"))
}

func (d *Drive) rclone(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "rclone", append([]string{"--config", d.conf}, args...)...)
}

// SignIn opens Google's page in the browser and waits for the answer.
func (d *Drive) SignIn(done func()) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.connected() {
		return nil
	}
	if d.signin != nil {
		d.signin.cancel() // start over when the page was closed
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	me := &attempt{cancel}
	d.signin, d.lastErr = me, ""
	// Write to another file first, so that an unfinished sign-in leaves nothing.
	tmp := d.conf + "." + random(4)
	cmd := exec.CommandContext(ctx, "rclone", "--config", tmp, "config", "create", "drive", "drive", "scope=drive.readonly")
	var out bytes.Buffer
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		cancel()
		d.signin = nil
		return err
	}
	go func() {
		defer cancel()
		defer os.Remove(tmp)
		err := cmd.Wait()
		if b, e := os.ReadFile(tmp); err == nil && (e != nil || !bytes.Contains(b, []byte("token"))) {
			err = errors.New("Google gave no access")
		}
		d.mu.Lock()
		if d.signin != me { // replaced, or signed out
			d.mu.Unlock()
			return
		}
		if err == nil {
			err = os.Rename(tmp, d.conf)
		}
		d.signin = nil
		if err != nil {
			d.lastErr = "the sign-in did not finish"
		} else {
			d.account++
		}
		d.mu.Unlock()
		if err == nil {
			done()
		}
	}()
	return nil
}

// SignOut forgets the account on this computer.
func (d *Drive) SignOut() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stop()
	d.account++
	d.lastErr = ""
	if err := os.Remove(d.conf); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Close stops the file server and a sign-in under way.
func (d *Drive) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stop()
}

func (d *Drive) stop() {
	if d.signin != nil {
		d.signin.cancel()
		d.signin = nil
	}
	if d.cmd != nil {
		d.cmd.Process.Kill()
		<-d.exited
		d.cmd = nil
	}
}

// Start runs the file server if it is not running. It answers only to this
// computer, and only with a password made up for this run.
func (d *Drive) Start(ctx context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.connected() {
		return errors.New("Google Drive is not connected")
	}
	if d.cmd != nil {
		select {
		case <-d.exited:
			d.cmd = nil
		default:
			return nil
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	addr := l.Addr().String()
	l.Close()
	user, pass := random(8), random(24)
	cmd := d.rclone(context.Background(), "serve", "http", Prefix, "--addr", addr, "--read-only", "--drive-skip-gdocs",
		"--vfs-read-chunk-size", "16M", "--vfs-read-chunk-size-limit", "128M", "--buffer-size", "32M", "--dir-cache-time", "10m")
	cmd.Env = append(os.Environ(), "RCLONE_USER="+user, "RCLONE_PASS="+pass)
	if err := cmd.Start(); err != nil {
		return err
	}
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()
	for i := 0; i < 100; i++ {
		select {
		case <-exited:
			return errors.New("rclone stopped; try connecting Google Drive again")
		case <-ctx.Done():
			cmd.Process.Kill()
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
			c.Close()
			d.cmd, d.exited = cmd, exited
			d.base = &url.URL{Scheme: "http", User: url.UserPassword(user, pass), Host: addr, Path: "/"}
			return nil
		}
	}
	cmd.Process.Kill()
	return errors.New("rclone did not start")
}

// URL is where a file can be read while the server runs.
func (d *Drive) URL(path string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.base == nil {
		return "http://127.0.0.1:1/not-started"
	}
	u := *d.base
	u.Path = "/" + strings.TrimPrefix(path, Prefix) // String escapes it
	return u.String()
}

// File is one file in Drive.
type File struct {
	Path     string
	Size     int64
	Modified time.Time
}

// List returns every file with one of the extensions, such as "mkv".
func (d *Drive) List(ctx context.Context, extensions []string) ([]File, error) {
	var stderr bytes.Buffer
	cmd := d.rclone(ctx, "lsjson", Prefix, "--recursive", "--files-only", "--fast-list", "--no-mimetype", "--drive-skip-gdocs",
		"--ignore-case", "--include", "*.{"+strings.Join(extensions, ",")+"}")
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		line, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n")
		return nil, fmt.Errorf("could not list Google Drive: %w: %s", err, line)
	}
	var in []struct {
		Path    string
		Size    int64
		ModTime time.Time
	}
	if err := json.Unmarshal(out, &in); err != nil {
		return nil, err
	}
	files := []File{}
	for _, f := range in {
		files = append(files, File{Prefix + f.Path, f.Size, f.ModTime})
	}
	return files, nil
}

func random(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

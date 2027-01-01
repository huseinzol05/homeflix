// Package torrents downloads movies from torrents, through a Real-Debrid account
// or straight from other people. It saves only videos and subtitles, and stops
// sharing when a download is finished.
package torrents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/anacrolix/generics"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"golang.org/x/time/rate"
)

const (
	spare      = 5 << 30 // disk space to leave free
	burst      = 2 << 20
	uploadRate = 1 << 20 // bytes per second; some sharing is what makes peers send
	// While the TV plays, the movie comes first.
	busyDown, busyUp = 4 << 20, 256 << 10
)

// Item is one download.
type Item struct {
	ID             string `json:"id"` // the info hash
	Name           string `json:"name"`
	Magnet         string `json:"magnet"`
	Added          int64  `json:"added"`
	Paused         bool   `json:"paused"`
	Done           bool   `json:"done"`
	Size           int64  `json:"size"` // of the wanted files
	Have           int64  `json:"have"`
	Error          string `json:"error"`
	Debrid         bool   `json:"debrid"` // through Real-Debrid
	Remote         string `json:"remote"` // the torrent's ID there
	Root           string `json:"root"`
	Stage          string `json:"stage"`
	worker         chan struct{}
	progress       time.Time
	remoteProgress float64
	high           int64

	// These are not worth keeping.
	Speed float64 `json:"speed"` // bytes per second
	Peers int     `json:"peers"`
	Note  string  `json:"note"`

	t      *torrent.Torrent
	wanted []*torrent.File
	opened bool
	cancel context.CancelFunc // ends the Real-Debrid download
	last   int64              // Have at the last tick
}

// Manager runs the downloads.
type Manager struct {
	dir, state string
	wantFile   func(name string) bool
	finished   func()
	tune       func(*torrent.ClientConfig) // for tests

	debrid *debrid

	op       sync.Mutex // serialize commands while a stopped worker drains outside mu
	closed   chan struct{}
	stall    time.Duration
	mu       sync.Mutex
	items    map[string]*Item
	client   *torrent.Client
	pieces   storage.PieceCompletion
	files    storage.ClientImplCloser
	down, up *rate.Limiter
}

// New loads the downloads kept in the folder state. Files go to dir. wantFile
// picks the files worth saving, and finished is called after each download.
func New(dir, state string, wantFile func(string) bool, finished func()) (*Manager, error) {
	return open(dir, state, wantFile, finished, nil, nil)
}

func open(dir, state string, wantFile func(string) bool, finished func(), tune func(*torrent.ClientConfig), tuneDebrid func(*debrid)) (*Manager, error) {
	m := &Manager{closed: make(chan struct{}), stall: 30 * time.Minute, dir: dir, state: state, wantFile: wantFile, finished: finished, tune: tune, debrid: newDebrid(filepath.Join(state, "realdebrid.json")), items: map[string]*Item{},
		down: rate.NewLimiter(rate.Inf, burst), up: rate.NewLimiter(uploadRate, burst)}
	if tuneDebrid != nil {
		tuneDebrid(m.debrid)
	}
	if err := os.MkdirAll(state, 0o700); err != nil {
		return nil, err
	}
	if b, err := os.ReadFile(m.listPath()); err == nil {
		list := []*Item{}
		if err := json.Unmarshal(b, &list); err != nil {
			return nil, fmt.Errorf("%s: %w", m.listPath(), err)
		}
		for _, i := range list {
			if i.Root == "" {
				i.Root = m.dir
			}
			m.items[i.ID] = i
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, i := range m.items {
		i.Speed, i.Peers, i.Note = 0, 0, ""
		if i.Done {
			i.cleanup()
		} else if !i.Paused {
			m.start(i)
		}
	}
	m.save()
	go m.loop()
	return m, nil
}

func (m *Manager) listPath() string             { return filepath.Join(m.state, "downloads.json") }
func (m *Manager) torrentPath(id string) string { return filepath.Join(m.state, id+".torrent") }

// save keeps the list. m.mu must be held, as for every method below that is not
// exported.
func (m *Manager) save() bool {
	b, _ := json.MarshalIndent(m.list(), "", "  ")
	tmp := m.listPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		log.Print(err)
		return false
	}
	if err := os.Rename(tmp, m.listPath()); err != nil {
		log.Print(err)
		return false
	}
	return true
}

func (m *Manager) list() []Item {
	out := []Item{}
	for _, i := range m.items {
		out = append(out, *i)
	}
	sort.Slice(out, func(a, b int) bool {
		return out[a].Added > out[b].Added || out[a].Added == out[b].Added && out[a].Name < out[b].Name
	})
	return out
}

// List returns the downloads, newest first.
func (m *Manager) List() []Item {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.list()
}

// AddMagnet starts a download from a magnet link.
func (m *Manager) AddMagnet(link string) error {
	link = strings.TrimSpace(link)
	if !strings.HasPrefix(strings.ToLower(link), "magnet:") {
		return errors.New("that is not a magnet link")
	}
	spec, err := torrent.TorrentSpecFromMagnetUri(link)
	if err != nil || spec.InfoHash == (metainfo.Hash{}) {
		return errors.New("that magnet link does not work")
	}
	name := spec.DisplayName
	if name == "" {
		name = "Getting the name"
	}
	return m.add(&Item{ID: spec.InfoHash.HexString(), Name: name, Magnet: link}, nil)
}

// AddFile starts a download from the contents of a .torrent file.
func (m *Manager) AddFile(b []byte) error {
	mi, err := metainfo.Load(bytes.NewReader(b))
	if err != nil {
		return errors.New("that is not a torrent file")
	}
	info, err := mi.UnmarshalInfo()
	if err != nil {
		return errors.New("that torrent file does not work")
	}
	return m.add(&Item{ID: mi.HashInfoBytes().HexString(), Name: info.BestName()}, b)
}

func (m *Manager) add(i *Item, file []byte) error {
	m.op.Lock()
	defer m.op.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	select {
	case <-m.closed:
		return errors.New("downloads are closed")
	default:
	}
	if old := m.items[i.ID]; old != nil && !old.Done {
		return errors.New("that is already in the list")
	}
	if file != nil {
		if err := os.WriteFile(m.torrentPath(i.ID), file, 0o600); err != nil {
			return err
		}
	}
	i.Added = time.Now().Unix()
	i.Debrid = m.debrid.state().Connected
	i.Root = m.dir
	m.items[i.ID] = i
	m.start(i)
	m.save()
	return nil
}

// Pause stops a download and keeps what it has.
func (m *Manager) Pause(id string) error {
	return m.with(id, func(i *Item) {
		if i.Done {
			return
		}
		m.stop(i)
		i.Paused = true
	})
}

// Resume goes on with a download.
func (m *Manager) Resume(id string) error {
	return m.with(id, func(i *Item) {
		if i.Done || i.t != nil || i.cancel != nil {
			return
		}
		m.stop(i)
		i.Paused, i.Error = false, ""
		m.start(i)
	})
}

// Direct goes on without Real-Debrid.
func (m *Manager) Direct(id string) error {
	return m.with(id, func(i *Item) {
		if i.Done || !i.Debrid {
			return
		}
		m.stop(i)
		m.forget(i)
		if i.Stage != "" {
			i.Paused, i.Error = true, "could not clear the previous staging folder"
			return
		}
		i.Debrid, i.Paused, i.Error, i.Size, i.Have = false, false, "", 0, 0
		m.start(i)
	})
}

// forget deletes what an unfinished download left here and at Real-Debrid.
func (m *Manager) forget(i *Item) {
	i.cleanup()
	if i.Remote != "" {
		go func(id string) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if err := m.debrid.call(ctx, "DELETE", "/torrents/delete/"+url.PathEscape(id), nil, nil); err != nil {
				log.Print(err)
			}
		}(i.Remote)
		i.Remote = ""
	}
}

// Account tells whether Real-Debrid is connected.
func (m *Manager) Account() Account { return m.debrid.state() }

// SignIn starts connecting Real-Debrid. The code to type is then in Account.
func (m *Manager) SignIn(ctx context.Context) error { return m.debrid.signIn(ctx) }

// SignOut disconnects Real-Debrid and pauses what was coming through it.
func (m *Manager) SignOut() {
	m.op.Lock()
	defer m.op.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, i := range m.items {
		if i.Debrid && !i.Done {
			m.stop(i)
			i.Paused = true
		}
	}
	m.debrid.signOut()
	m.save()
}

// Remove takes a download off the list. Finished files stay; an unfinished
// download's partial files are deleted.
func (m *Manager) Remove(id string) error {
	return m.with(id, func(i *Item) {
		m.stop(i)
		if !i.Done {
			m.forget(i)
		} else {
			i.cleanup()
		}
		os.Remove(m.torrentPath(id))
		delete(m.items, id)
	})
}

func (m *Manager) with(id string, f func(*Item)) error {
	m.op.Lock()
	defer m.op.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	select {
	case <-m.closed:
		return errors.New("downloads are closed")
	default:
	}
	i := m.items[id]
	if i == nil {
		return errors.New("that download is gone")
	}
	f(i)
	m.save()
	m.rest()
	return nil
}

// Busy slows the downloads down while the TV needs the network.
func (m *Manager) Busy(busy bool) {
	down, up := rate.Inf, rate.Limit(uploadRate)
	if busy {
		down, up = busyDown, busyUp
	}
	if m.down.Limit() != down {
		m.down.SetLimit(down)
		m.up.SetLimit(up)
	}
}

// Close stops everything and keeps the state for the next start.
func (m *Manager) Close() {
	m.op.Lock()
	defer m.op.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	select {
	case <-m.closed:
		return
	default:
		close(m.closed)
	}
	m.save()
	for _, i := range m.items {
		m.stop(i)
	}
	m.rest()
}

func (m *Manager) connect() error {
	if m.client != nil {
		return nil
	}
	pieces, err := storage.NewBoltPieceCompletion(m.state)
	if err != nil {
		return err
	}
	// Unfinished files end in .part, so the library does not show them.
	files := storage.NewFileOpts(storage.NewFileClientOpts{ClientBaseDir: m.state, PieceCompletion: pieces, UsePartFiles: generics.Some(true), KeepFileModes: true})
	c := torrent.NewDefaultClientConfig()
	c.DataDir, c.DefaultStorage = m.state, files
	c.ListenPort = 0
	c.NoDefaultPortForwarding = true // leave the router alone
	c.Seed = false
	c.DisableWebtorrent = true
	c.DownloadRateLimiter, c.UploadRateLimiter = m.down, m.up
	if m.tune != nil {
		m.tune(c)
	}
	client, err := torrent.NewClient(c)
	if err != nil {
		files.Close()
		return err
	}
	m.client, m.files, m.pieces = client, files, pieces
	return nil
}

// rest closes the client when nothing is downloading, so that no port is open.
func (m *Manager) rest() {
	if m.client == nil {
		return
	}
	for _, i := range m.items {
		if i.t != nil {
			return
		}
	}
	m.client.Close()
	m.files.Close()
	m.client, m.files, m.pieces = nil, nil, nil
}

func (m *Manager) start(i *Item) {
	i.last = i.Have
	i.progress, i.high, i.remoteProgress = time.Now(), 0, 0
	if err := i.initStage(); err != nil {
		i.Error, i.Paused = err.Error(), true
		return
	}
	if i.Debrid {
		ctx, cancel := context.WithCancel(context.Background())
		i.cancel, i.opened = cancel, false
		i.worker = make(chan struct{})
		go func(done chan struct{}) {
			finished := m.viaDebrid(ctx, i)
			close(done)
			if finished {
				m.finished()
			}
		}(i.worker)
		return
	}
	fail := func(err error) { i.Error, i.Paused = err.Error(), true }
	if err := m.connect(); err != nil {
		fail(err)
		return
	}
	var spec *torrent.TorrentSpec
	if mi, err := metainfo.LoadFromFile(m.torrentPath(i.ID)); err == nil {
		if spec, err = torrent.TorrentSpecFromMetaInfoErr(mi); err != nil {
			fail(err)
			return
		}
	} else if spec, err = torrent.TorrentSpecFromMagnetUri(i.Magnet); err != nil {
		fail(errors.New("the magnet link does not work"))
		return
	}
	spec.Storage = storage.NewFileOpts(storage.NewFileClientOpts{ClientBaseDir: i.staging(), PieceCompletion: m.pieces, UsePartFiles: generics.Some(true), KeepFileModes: true})
	t, _, err := m.client.AddTorrentSpec(spec)
	if err != nil {
		fail(err)
		return
	}
	i.t, i.opened, i.wanted = t, false, nil
}

// Persist completion before removing the only restartable copy.
func (m *Manager) complete(i *Item) {
	i.Done, i.Have = true, i.Size
	if m.save() {
		i.cleanup()
	}
}

func (m *Manager) stop(i *Item) {
	if i.t != nil {
		i.t.Drop()
	}
	if i.worker != nil {
		if i.cancel != nil {
			i.cancel()
		}
		done := i.worker
		m.mu.Unlock()
		<-done
		m.mu.Lock()
		i.worker = nil
	}
	i.t, i.cancel, i.wanted, i.opened, i.Speed, i.Peers, i.Note = nil, nil, nil, false, 0, 0, ""
}

// choose picks the files once the torrent's contents are known.
func (m *Manager) choose(i *Item) error {
	i.Name, i.opened = i.t.Name(), true
	var b bytes.Buffer
	mi := i.t.Metainfo()
	if err := mi.Write(&b); err != nil {
		return err
	}
	path := m.torrentPath(i.ID)
	if err := os.WriteFile(path+".tmp", b.Bytes(), 0600); err != nil {
		return err
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return err
	}
	i.Size, i.Have = 0, 0
	for _, f := range i.t.Files() {
		if m.wantFile(f.Path()) {
			i.wanted = append(i.wanted, f)
			i.Size += f.Length()
			i.Have += f.BytesCompleted()
		}
	}
	i.last = i.Have
	if len(i.wanted) == 0 {
		return errors.New("there is no video in this torrent")
	}
	if err := m.room(i); err != nil {
		return err
	}
	active := i.t
	i.t.SetOnWriteChunkError(func(err error) {
		go m.with(i.ID, func(i *Item) {
			if i.t != active {
				return
			}
			m.stop(i)
			i.Paused, i.Error = true, "could not write to the disk: "+err.Error()
		})
	})
	for _, f := range i.wanted {
		f.Download()
	}
	return nil
}

// room checks that i fits on the disk, next to what else is still coming.
func (m *Manager) room(i *Item) error {
	missing := i.Size - i.Have
	for _, o := range m.items {
		if o != i && o.opened && o.Root == i.Root {
			missing += o.Size - o.Have
		}
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(i.Root, &fs); err == nil && int64(fs.Bavail)*int64(fs.Bsize) < missing+spare {
		return fmt.Errorf("not enough disk space: %.1f GB is free, %.1f GB is still to come, and Homeflix leaves 5 GB", float64(fs.Bavail)*float64(fs.Bsize)/1e9, float64(missing)/1e9)
	}
	return nil
}

func (m *Manager) loop() {
	for tick := 1; ; tick++ {
		select {
		case <-m.closed:
			return
		case <-time.After(time.Second):
		}
		m.op.Lock()
		m.mu.Lock()
		done, changed, working := false, false, false
		for _, i := range m.items {
			if i.Have > i.high {
				i.high, i.progress = i.Have, time.Now()
			}
			if (i.cancel != nil || i.t != nil) && time.Since(i.progress) > m.stall {
				m.stop(i)
				i.Paused, i.Error, changed = true, "No progress for "+m.stall.String()+". Check the connection and resume.", true
				continue
			}
			if i.cancel != nil {
				working = true
				i.Speed = i.Speed*0.7 + float64(max(i.Have-i.last, 0))*0.3
				i.last = i.Have
			}
			if i.t == nil {
				continue
			}
			working = true
			i.Peers = i.t.Stats().ActivePeers
			if !i.opened {
				select {
				case <-i.t.GotInfo():
				default:
					continue
				}
				changed = true
				if err := m.choose(i); err != nil {
					m.stop(i)
					i.Paused, i.Error = true, err.Error()
					continue
				}
			}
			have := int64(0)
			for _, f := range i.wanted {
				have += f.BytesCompleted()
			}
			i.Speed = i.Speed*0.7 + float64(max(have-i.last, 0))*0.3

			i.Have, i.last = have, have
			if have < i.Size || !verified(i.wanted) {
				continue
			}
			files := []output{}
			for _, f := range i.wanted {
				files = append(files, output{f.Path(), f.Length()})
			}
			m.stop(i)
			if err := i.publish(files); err != nil {
				i.Paused, i.Error, changed = true, err.Error(), true
				continue
			}
			m.complete(i)
			done = true
		}
		if changed || tick%15 == 0 && working {
			m.save()
		}
		m.rest()
		m.mu.Unlock()
		m.op.Unlock()
		if done {
			m.finished()
		}
	}
}

// BytesCompleted includes dirty chunks still waiting for verification.
func verified(files []*torrent.File) bool {
	for _, f := range files {
		for _, p := range f.State() {
			if !p.Ok || !p.Complete || p.Checking || p.Marking || p.MissingPieceLayerHash {
				return false
			}
		}
	}
	return true
}

// View omits private tracker links, remote IDs and filesystem paths.
type View struct {
	ID     string  `json:"id"`
	Name   string  `json:"name"`
	Added  int64   `json:"added"`
	Paused bool    `json:"paused"`
	Done   bool    `json:"done"`
	Size   int64   `json:"size"`
	Have   int64   `json:"have"`
	Error  string  `json:"error"`
	Debrid bool    `json:"debrid"`
	Speed  float64 `json:"speed"`
	Peers  int     `json:"peers"`
	Note   string  `json:"note"`
}

func (m *Manager) Views() []View {
	out := []View{}
	for _, i := range m.List() {
		out = append(out, View{i.ID, i.Name, i.Added, i.Paused, i.Done, i.Size, i.Have, i.Error, i.Debrid, i.Speed, i.Peers, i.Note})
	}
	return out
}

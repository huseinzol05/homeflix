package torrents

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

// offline keeps the test on this computer.
func offline(c *torrent.ClientConfig) {
	c.NoDHT, c.DisableTrackers, c.DisablePEX, c.DisableIPv6 = true, true, true, true
	c.ListenHost = func(string) string { return "127.0.0.1" }
}

func wait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("timed out: " + what)
}

func TestDownload(t *testing.T) {
	// A folder to share: a video, a subtitle and two files nobody wants.
	src := t.TempDir()
	root := filepath.Join(src, "Example.Show.S01")
	os.MkdirAll(filepath.Join(root, "Subs"), 0o700)
	video := make([]byte, 24<<20+12345)
	rand.Read(video)
	for name, b := range map[string][]byte{"Example.Show.S01E01.mkv": video, "Subs/Example.Show.S01E01.srt": []byte("1\n"), "install.exe": video[:300000], "ad.txt": []byte("buy pro")} {
		if err := os.WriteFile(filepath.Join(root, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	info := metainfo.Info{PieceLength: 256 << 10}
	if err := info.BuildFromFilePath(root); err != nil {
		t.Fatal(err)
	}
	mi := metainfo.MetaInfo{}
	mi.InfoBytes, _ = bencode.Marshal(info)
	c := torrent.NewDefaultClientConfig()
	offline(c)
	c.DataDir, c.Seed, c.ListenPort, c.NoDefaultPortForwarding = src, true, 0, true
	seeder, err := torrent.NewClient(c)
	if err != nil {
		t.Fatal(err)
	}
	defer seeder.Close()
	st, err := seeder.AddTorrent(&mi)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.VerifyData(); err != nil {
		t.Fatal(err)
	}

	dir, state := t.TempDir(), t.TempDir()
	want := func(n string) bool { return strings.HasSuffix(n, ".mkv") || strings.HasSuffix(n, ".srt") }
	finished := make(chan bool, 1)
	m, err := open(dir, state, want, func() { finished <- true }, offline, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "https://example.com/a.torrent", "magnet:?xt=urn:btih:zz"} {
		if m.AddMagnet(bad) == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
	if m.AddFile([]byte("not a torrent")) == nil {
		t.Error("junk must be refused")
	}
	m.down.SetLimit(6 << 20) // slow enough to pause halfway
	link := fmt.Sprintf("magnet:?xt=urn:btih:%s&x.pe=127.0.0.1:%d", mi.HashInfoBytes().HexString(), seeder.LocalPort())
	if err := m.AddMagnet(link); err != nil {
		t.Fatal(err)
	}
	if m.AddMagnet(link) == nil {
		t.Error("the same link twice must be refused")
	}
	one := func() Item { return m.List()[0] }
	wait(t, "a part", func() bool { return one().Have > 4<<20 })
	id := one().ID
	m.mu.Lock()
	ready := verified(m.items[id].wanted)
	m.mu.Unlock()
	if ready {
		t.Fatal("unverified pieces must prevent publication")
	}
	current := one()
	stage := current.staging()
	if _, err := os.Stat(stage); err != nil {
		t.Fatal(err)
	}
	if err := m.Pause(id); err != nil {
		t.Fatal(err)
	}
	had := one().Have
	if _, err := os.Stat(filepath.Join(dir, "Example.Show.S01/Example.Show.S01E01.mkv")); err == nil {
		t.Error("an unfinished video must not have its final name")
	}
	m.Close()

	// A new start goes on from there.
	m, err = open(t.TempDir(), state, want, func() { finished <- true }, offline, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if i := one(); i.Root != dir || i.staging() != stage || !i.Paused || i.Have != had || i.Name != "Example.Show.S01" {
		t.Errorf("after a restart: %+v", i)
	}
	if err := m.Resume(id); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.items[id].t.AddClientPeer(seeder)
	m.mu.Unlock()
	wait(t, "contents", func() bool { return one().Have > 0 && one().Peers >= 0 && one().Have >= had })
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		t.Fatalf("not finished: %+v", one())
	}
	if i := one(); !i.Done || i.Have != i.Size || i.Error != "" {
		t.Errorf("at the end: %+v", i)
	}
	got, err := os.ReadFile(filepath.Join(dir, "Example.Show.S01/Example.Show.S01E01.mkv"))
	if err != nil || !bytes.Equal(got, video) {
		t.Errorf("the video differs: %v", err)
	}
	files := []string{}
	filepath.WalkDir(dir, func(p string, d os.DirEntry, _ error) error {
		if !d.IsDir() {
			files = append(files, filepath.Base(p))
		}
		return nil
	})
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Fatal("staging was not removed")
	}
	if len(files) != 2 {
		t.Errorf("only the video and the subtitle may be left: %v", files)
	}
	m.mu.Lock()
	if m.client != nil {
		t.Error("the client must close when nothing is left to do")
	}
	m.mu.Unlock()
	if err := m.Remove(id); err != nil || len(m.List()) != 0 {
		t.Errorf("remove: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "Example.Show.S01/Example.Show.S01E01.mkv")); err != nil {
		t.Error("removing a finished download must keep its files")
	}
}

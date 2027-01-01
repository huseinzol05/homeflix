package torrents

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPublishAndCleanup(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	i := Item{ID: strings.Repeat("a", 40), Root: dir}
	if err := i.initStage(); err != nil {
		t.Fatal(err)
	}
	put := func(p, s string) {
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{"movie.mkv", "movie.mkv.part", "movie.mkv.rd.part", "ad.txt"} {
		put(filepath.Join(dir, n), "old")
	}
	put(filepath.Join(i.staging(), "movie.mkv"), "new")
	if i.publish([]output{{"movie.mkv", 3}}) == nil {
		t.Fatal("accepted a same-size collision")
	}
	if err := os.Symlink(outside, filepath.Join(dir, "Show")); err != nil {
		t.Fatal(err)
	}
	put(filepath.Join(i.staging(), "Show/a.mkv"), "new")
	if i.publish([]output{{"Show/a.mkv", 3}}) == nil {
		t.Fatal("followed a symlink")
	}
	if _, err := os.Stat(filepath.Join(outside, "a.mkv")); !os.IsNotExist(err) {
		t.Fatal("escaped the download folder")
	}
	i.cleanup()
	for _, n := range []string{"movie.mkv", "movie.mkv.part", "movie.mkv.rd.part", "ad.txt"} {
		if b, err := os.ReadFile(filepath.Join(dir, n)); err != nil || string(b) != "old" {
			t.Fatalf("changed %s", n)
		}
	}
	i.Root = t.TempDir()
	if err := os.Symlink(outside, filepath.Join(i.Root, ".homeflix")); err != nil {
		t.Fatal(err)
	}
	if i.initStage() == nil {
		t.Fatal("accepted symlink staging")
	}
}

func TestPrivateDownloadErrors(t *testing.T) {
	i := &Item{ID: strings.Repeat("b", 40), Root: t.TempDir(), Magnet: "private-tracker", Remote: "private-id"}
	if err := i.initStage(); err != nil {
		t.Fatal(err)
	}
	m := &Manager{items: map[string]*Item{i.ID: i}, debrid: newDebrid(""), wantFile: func(string) bool { return true }}
	root, err := os.OpenRoot(i.staging())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	err = m.copyFile(context.Background(), i, root, output{"film.mkv", 10}, srv.URL+"/private-signed-url")
	if err == nil || strings.Contains(err.Error(), "private") {
		t.Fatalf("unexpected error %v", err)
	}
	i.Error = err.Error()
	b, err := json.Marshal(m.Views())
	if err != nil || strings.Contains(string(b), "private") || strings.Contains(string(b), i.Root) {
		t.Fatalf("private data in view %s", b)
	}
	var remote remoteTorrent
	if err := json.Unmarshal([]byte(`{"files":[{"path":"a/movie.mkv","bytes":3,"selected":1},{"path":"b/movie.mkv","bytes":3,"selected":1}],"links":["a","b"]}`), &remote); err != nil {
		t.Fatal(err)
	}
	if err := m.copyDown(context.Background(), i, &remote); err == nil || !strings.Contains(err.Error(), "same name") {
		t.Fatalf("ambiguous names: %v", err)
	}
}

func TestAPIReadTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
	}))
	defer srv.Close()
	d := newDebrid("")
	d.timeout = 100 * time.Millisecond
	req, _ := http.NewRequest("GET", srv.URL, nil)
	if err := d.do(req, nil); err == nil {
		t.Fatal("stalled response did not time out")
	}
}

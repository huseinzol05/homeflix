package app

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"homeflix/gdrive"
	"homeflix/media"
)

// TestDrive runs rclone on a local folder in place of Google Drive.
func TestDrive(t *testing.T) {
	for _, tool := range []string{"rclone", "ffmpeg"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("no " + tool)
		}
	}
	dir, conf := t.TempDir(), filepath.Join(t.TempDir(), "rclone.conf")
	sub := filepath.Join(dir, "Kids & co #1")
	os.Mkdir(sub, 0o700)
	srt := "1\n00:00:01,000 --> 00:00:02,000\nhello\n"
	os.WriteFile(filepath.Join(sub, "Ünï 100% fun? (2020).en.srt"), []byte(srt), 0o600)
	os.WriteFile(filepath.Join(sub, "notes.txt"), []byte("x"), 0o600)
	film := filepath.Join(sub, "Ünï 100% fun? (2020).mkv")
	if b, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc=s=640x360:r=24:d=6", "-f", "lavfi", "-i", "sine=d=6",
		"-i", filepath.Join(sub, "Ünï 100% fun? (2020).en.srt"), "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-c:s", "srt", film).CombinedOutput(); err != nil {
		t.Fatal(err, string(b))
	}
	d := gdrive.New(conf)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	if d.Connected() || d.Start(ctx) == nil {
		t.Fatal("must not run before the sign-in")
	}
	os.WriteFile(conf, []byte("[drive]\ntype = alias\nremote = "+dir+"\n"), 0o600)
	if err := d.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	files, err := d.List(ctx, media.Extensions())
	if err != nil || len(files) != 2 {
		t.Fatalf("got %v, %v", files, err)
	}
	names, video := map[string]int64{}, gdrive.File{}
	for _, f := range files {
		if media.IsVideo(f.Path) {
			video = f
		} else {
			names[f.Path] = f.Modified.Unix()
		}
	}
	m, err := media.ProbeRemote(ctx, video.Path, video.Size, video.Modified.Unix(), names, d.URL)
	if err != nil {
		t.Fatal(err)
	}
	if m.Year != 2020 || len(m.Subs) != 2 || m.Subs[0].Label != "English" {
		t.Errorf("got %+v", m)
	}
	cache := t.TempDir()
	if !media.QuickVTT(m, m.Subs[0], cache) || media.QuickVTT(m, m.Subs[1], cache) {
		t.Error("only the subtitle file is quick to get")
	}
	if b, err := media.VTT(ctx, m, m.Subs[0], cache); err != nil || !strings.Contains(string(b), "hello") {
		t.Errorf("subtitle file: %q %v", b, err)
	}
	if err := media.WarmVTT(ctx, m, cache); err != nil || !media.QuickVTT(m, m.Subs[1], cache) {
		t.Errorf("subtitles in the movie: %v", err)
	}
	if _, err := media.Art(ctx, m, cache); err != nil {
		t.Error(err)
	}
	var out bytes.Buffer
	if err := media.Convert(ctx, &out, m, m.OnFrame(3), 0, 1920); err != nil || out.Len() < 10000 {
		t.Errorf("converted %d bytes: %v", out.Len(), err)
	}
	// A file sent as it is must keep ranges, which seeking needs.
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Range", "bytes=100-199")
	w := httptest.NewRecorder()
	passOn(w, r, d.URL(video.Path))
	want, _ := os.ReadFile(film)
	if w.Code != 206 || !bytes.Equal(w.Body.Bytes(), want[100:200]) {
		t.Errorf("range: %d, %d bytes", w.Code, w.Body.Len())
	}
	// Nobody without the password may read the files.
	u := d.URL(video.Path)
	bare := "http://" + u[strings.Index(u, "@")+1:]
	resp, err := http.Get(bare)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("without the password: %d", resp.StatusCode)
	}
	// The password must not reach messages, which the page shows.
	gone := *m
	gone.Path += ".missing"
	if err := media.Convert(ctx, io.Discard, &gone, 0, 0, 1920); err == nil || strings.Contains(err.Error(), u[strings.Index(u, "//"):strings.Index(u, "@")]) {
		t.Errorf("message: %v", err)
	}
	d.Close()
	if _, err := http.Get(bare); err == nil {
		t.Error("the server must be gone after Close")
	}
}

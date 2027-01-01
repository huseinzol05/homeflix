package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/huseinzol05/homeflix/media"
)

// TestDriveFolder scans a folder laid out like the one of Google's Drive app.
func TestDriveFolder(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	home := t.TempDir()
	dir := filepath.Join(home, "Library/CloudStorage/GoogleDrive-someone@example.com/My Drive/Pups & co #1/Season 1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "02 - 100% fun?.mkv")
	if b, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=s=640x360:r=24:d=4", "-c:v", "libx264", "-pix_fmt", "yuv420p", file).CombinedOutput(); err != nil {
		t.Fatal(err, string(b))
	}
	// Episodes show from 15 MB; the padding does not disturb the video.
	f, _ := os.OpenFile(file, os.O_WRONLY, 0)
	f.Truncate(media.MinEpisode)
	f.Close()
	a := &App{home: home}
	a.scan()
	if len(a.movies) != 1 {
		t.Fatalf("got %d movies", len(a.movies))
	}
	m := a.movies[0]
	if !m.Remote || m.Episode == nil || m.Episode.Show != "Pups & co #1" || m.Episode.Number != 2 {
		t.Errorf("got %+v %+v", m, m.Episode)
	}
	if media.InCloud("/Users/x/Movies/a.mkv") {
		t.Error("a local file is not in the cloud")
	}
	if media.QuickVTT(m, media.Subtitle{Stream: 2}, home) || !media.QuickVTT(m, media.Subtitle{Path: "/x.srt"}, home) {
		t.Error("only subtitle files are quick in the cloud")
	}
}

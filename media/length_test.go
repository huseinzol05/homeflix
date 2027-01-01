package media

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The TV only plays a converted stream evenly when its header has the length.
func TestStreamHasLength(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	src := filepath.Join(t.TempDir(), "a.mkv")
	if b, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=s=640x360:r=24:d=8", "-f", "lavfi", "-i", "sine=d=8", "-c:v", "libx264", "-pix_fmt", "yuv420p", src).CombinedOutput(); err != nil {
		t.Fatal(err, string(b))
	}
	m, err := Probe(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := Convert(context.Background(), &b, m, m.OnFrame(3), 0, 1920); err != nil {
		t.Fatal(err)
	}
	// Only the header, as the TV sees it before the first piece.
	head := b.Bytes()[:bytes.Index(b.Bytes(), []byte("moof"))-4]
	boxes := 0
	each(head, func(kind string, moov []byte) {
		if kind != "moov" {
			return
		}
		same := append([]byte{0, 0, 0, 0, 'm', 'o', 'o', 'v'}, moov...)
		setLength(same, m.Duration-m.OnFrame(3))
		if !bytes.Equal(same[8:], moov) {
			t.Error("the header has another length")
		}
		setLength(same, 0)
		for i := range moov {
			if moov[i] != same[8+i] {
				boxes++
			}
		}
	})
	if boxes < 10 { // five boxes, at least two bytes each
		t.Errorf("only %d bytes of length in the header", boxes)
	}
	out := filepath.Join(t.TempDir(), "b.mp4")
	os.WriteFile(out, b.Bytes(), 0o600)
	if p, err := exec.Command("ffprobe", "-v", "warning", "-show_entries", "format=duration", "-of", "csv=p=0", out).CombinedOutput(); err != nil || !strings.HasPrefix(string(p), "5.") && !strings.HasPrefix(string(p), "4.9") {
		t.Errorf("ffprobe says %s %v", p, err)
	}
}

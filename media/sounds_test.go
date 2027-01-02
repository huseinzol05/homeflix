package media

import (
	"bytes"
	"context"
	"math"
	"os/exec"
	"path/filepath"
	"testing"
)

// The chosen sound track is the one that is heard.
func TestSounds(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	src := filepath.Join(t.TempDir(), "two.mp4")
	run(t, "-f", "lavfi", "-i", "testsrc=s=320x180:r=24:d=4", "-f", "lavfi", "-i", "sine=f=400:d=4", "-f", "lavfi", "-i", "sine=f=1600:d=4",
		"-map", "0:v", "-map", "1:a", "-map", "2:a", "-map", "2:a", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-ac:a:1", "6",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=may", src)
	m, err := Probe(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Sounds) != 3 || m.Sounds[0].Label != "English" || m.Sounds[1].Label != "Malay 5.1" || m.Sounds[2].Label != "Sound track 3" {
		t.Fatalf("got %+v", m.Sounds)
	}
	if second := m.WithSound(1); !m.Direct || !m.Web || second.Direct || second.Web || second.Channels != 6 || PreparedPath(m, "", 320) == PreparedPath(second, "", 320) {
		t.Errorf("only the first track can go out as it is: %+v", second)
	}
	marked := filepath.Join(t.TempDir(), "marked.mp4")
	run(t, "-i", src, "-map", "0", "-c", "copy", "-disposition:a:0", "0", "-disposition:a:1", "default", marked)
	if m, err := Probe(context.Background(), marked); err != nil || m.Direct || m.Web {
		t.Errorf("players would take the second track of this one: %v %+v", err, m)
	}
	for i, want := range []float64{400, 1600} {
		var out bytes.Buffer
		if err := Convert(context.Background(), &out, m.WithSound(i), 1, 0, 320); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-i", "pipe:0", "-map", "0:a", "-ac", "1", "-f", "s16le", "-")
		cmd.Stdin = &out
		pcm, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		up, last := 0, int16(0)
		for i := 48000; i+1 < 48000*4; i += 2 { // 1.5 s
			v := int16(uint16(pcm[i]) | uint16(pcm[i+1])<<8)
			if last < 0 && v >= 0 {
				up++
			}
			last = v
		}
		if got := float64(up) / 1.5; math.Abs(got-want) > 20 {
			t.Errorf("track %d: %.0f Hz, not %.0f", i, got, want)
		}
	}
}

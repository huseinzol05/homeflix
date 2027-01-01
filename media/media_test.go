package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseName(t *testing.T) {
	for in, want := range map[string]struct {
		title string
		year  int
	}{
		"Example.Movie.2026.2160p.4K.WEB.x265.10bit.AAC5.1-[GROUP].mkv": {"Example Movie", 2026},
		"2001.A.Space.Story.1968.1080p.mkv":                             {"2001 A Space Story", 1968},
		"Holiday (2019) [1080p].mp4":                                    {"Holiday", 2019},
		"1917.mkv":                                                      {"1917", 0},
		"our trip to the beach.mov":                                     {"our trip to the beach", 0},
	} {
		if title, year := ParseName(in); title != want.title || year != want.year {
			t.Errorf("%s: got %q %d", in, title, year)
		}
	}
}

func TestShift(t *testing.T) {
	in := "WEBVTT\n\n00:01.000 --> 00:02.000\nover\n\n1\n00:09.500 --> 00:11.000 align:left\nhalf\n\n01:00:00.000 --> 01:00:01.250\nlate\nline two\n"
	want := "WEBVTT\n\n00:00:00.000 --> 00:00:01.000 align:left\nhalf\n\n00:59:50.000 --> 00:59:51.250\nlate\nline two\n\n"
	if got := string(Shift([]byte(in), 10)); got != want {
		t.Errorf("got %q", got)
	}
}

// TestSync converts a clip that flashes and beeps every 5 seconds, from several
// points, and measures the gap between the flash and the beep.
func TestSync(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	src := filepath.Join(t.TempDir(), "sync.mkv")
	run(t, "-f", "lavfi", "-i", `color=black:s=640x360:r=24:d=21,drawbox=c=white:t=fill:enable='lt(mod(t\,5)\,0.1)'`,
		"-f", "lavfi", "-i", `aevalsrc='if(lt(mod(t\,5)\,0.1)\,sin(2*PI*1000*t)\,0)':s=48000:d=21,pan=5.1|c0=c0|c1=c0|c2=c0`,
		"-c:v", "libx265", "-x265-params", "log-level=error", "-preset", "ultrafast", "-pix_fmt", "yuv420p10le", "-c:a", "aac", src)
	m, err := Probe(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	if m.Direct {
		t.Error("10-bit video with 5.1 sound must be converted")
	}
	for _, c := range []struct {
		start float64
		sync  int
	}{{0, 0}, {3, 0}, {7.77, 0}, {3, 200}, {3, -200}} {
		var out bytes.Buffer
		if err := Convert(context.Background(), &out, m, m.OnFrame(c.start), c.sync, 1920); err != nil {
			t.Fatal(err)
		}
		gap := beepAfterFlash(t, out.Bytes()) * 1000
		t.Logf("from %.2fs, sound moved %d ms: beep %.1f ms after the flash", c.start, c.sync, gap)
		if d := gap - float64(c.sync); math.Abs(d) > 15 {
			t.Errorf("sound is %.1f ms off", d)
		}
	}
	dir := t.TempDir()
	if err := Prepare(context.Background(), m, dir, 1920, func(*os.Process) {}, func(float64) {}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(PreparedPath(m, dir, 1920))
	if err != nil {
		t.Fatal(err)
	}
	gap := beepAfterFlash(t, b) * 1000
	t.Logf("prepared file: beep %.1f ms after the flash", gap)
	if math.Abs(gap) > 15 {
		t.Errorf("prepared file: sound is %.1f ms off", gap)
	}
	if p, err := Probe(context.Background(), PreparedPath(m, dir, 1920)); err != nil || !p.Direct {
		t.Errorf("the prepared file must play as it is: %+v %v", p, err)
	}
}

// beepAfterFlash compares the last flash with the last beep, by timestamps.
func beepAfterFlash(t *testing.T, mp4 []byte) float64 {
	f := filepath.Join(t.TempDir(), "out.mp4")
	if err := os.WriteFile(f, mp4, 0o600); err != nil {
		t.Fatal(err)
	}
	const fps = 200
	pix := run(t, "-i", f, "-map", "0:v", "-vf", "fps=200:start_time=0,scale=1:1,format=gray", "-f", "rawvideo", "-")
	pcm := run(t, "-i", f, "-map", "0:a", "-af", "aresample=48000:async=1:first_pts=0", "-ac", "1", "-f", "s16le", "-")
	flash, beep := -1.0, -1.0
	for i := 1; i < len(pix); i++ {
		if pix[i] > 128 && pix[i-1] <= 128 {
			flash = float64(i) / fps
		}
	}
	quiet := 48000
	for i := 0; i+1 < len(pcm); i += 2 {
		if v := int16(binary.LittleEndian.Uint16(pcm[i:])); v > 3000 || v < -3000 {
			if quiet > 4800 {
				beep = float64(i/2) / 48000
			}
			quiet = 0
		} else {
			quiet++
		}
	}
	if flash < 0 || beep < 0 {
		t.Fatalf("no flash (%v) or beep (%v)", flash, beep)
	}
	return beep - flash
}

func run(t *testing.T, args ...string) []byte {
	t.Helper()
	var stderr strings.Builder
	cmd := exec.Command("ffmpeg", append([]string{"-nostdin", "-v", "error", "-y"}, args...)...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ffmpeg: %v %s", err, stderr.String())
	}
	return out
}

func TestSidecars(t *testing.T) {
	names := map[string]int64{"/m/Film.srt": 1, "/m/Film.en.srt": 1, "/m/Film2.srt": 1, "/m/Film": 1, "/other/Film.srt": 1}
	if got := matchSidecars("/m/Film.mkv", names); len(got) != 2 || got[0].Label != "English" || got[1].Label != "Subtitle file" {
		t.Errorf("got %+v", got)
	}
	if got := matchSidecars("/m/Film.srt.mkv", names); len(got) != 0 { // must not panic
		t.Errorf("got %+v", got)
	}
}

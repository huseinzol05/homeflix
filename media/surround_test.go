package media

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Surround sound is made louder on its way to stereo, without moving it.
func TestSurround(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	const beep = `if(lt(mod(t\,3)\,0.1)\,0.16*sin(2*PI*1000*t)\,0)`
	src := filepath.Join(t.TempDir(), "surround.mkv")
	run(t, "-f", "lavfi", "-i", `color=black:s=320x180:r=24000/1001:d=13,drawbox=c=white:t=fill:enable='lt(mod(t\,3)\,0.1)'`,
		"-f", "lavfi", "-i", "aevalsrc='"+strings.Repeat(beep+"|", 5)+beep+"':c=5.1:s=48000:d=13",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-c:a", "pcm_s16le", src)
	m, err := Probe(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	if m.Channels != 6 {
		t.Fatalf("%d channels", m.Channels)
	}
	ctx := context.Background()
	for _, ms := range []int{0, 200, -200} {
		var out bytes.Buffer
		if err := Convert(ctx, &out, m, m.OnFrame(1), ms, 320); err != nil {
			t.Fatal(err)
		}
		if gap := beepAfterFlash(t, out.Bytes())*1000 - float64(ms); math.Abs(gap) > 25 {
			t.Errorf("moved by %d ms: the sound is %.1f ms off", ms, gap)
		}
	}
	l, err := NewLive(ctx, m, 0, 320, 0, t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	f := l.Open(ctx)
	defer f.Close()
	all, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	if gap := beepAfterFlash(t, all) * 1000; math.Abs(gap) > 50 {
		t.Errorf("live: the sound is %.1f ms off", gap)
	}
	peak := func(channels int) (most int) {
		c := *m
		c.Channels = channels
		cmd := exec.Command("ffmpeg", Args(&c, 0, 0, 320)...)
		b, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		p := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-i", "pipe:0", "-map", "0:a", "-f", "s16le", "-")
		p.Stdin = bytes.NewReader(b)
		pcm, err := p.Output()
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i+1 < len(pcm); i += 2 {
			most = max(most, abs(int(int16(uint16(pcm[i])|uint16(pcm[i+1])<<8))))
		}
		return most
	}
	plain, loud := peak(2), peak(6)
	t.Logf("loudest sample: %d, and %d before", loud, plain)
	if float64(loud) < 1.8*float64(plain) || loud > 32000 {
		t.Errorf("%d is not louder than %d, or distorts", loud, plain)
	}
}

// Quiet and loud come closer together, and go back to normal soon.
func TestEvenSound(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	const tone = "if(between(t,2,4),0.25,0.01)*sin(2*PI*500*t)" // 28 dB apart
	pcm := run(t, "-f", "lavfi", "-i", "aevalsrc='"+strings.ReplaceAll(strings.Repeat(tone+"|", 5)+tone, ",", "\\,")+"':c=5.1:s=48000:d=6",
		"-af", "aresample=48000:async=1000:first_pts=0"+fmt.Sprintf(surround, 30), "-f", "s16le", "-")
	level := func(from, to float64) float64 {
		sum, n := 0.0, 0
		for i := int(from*48000) * 4; i < int(to*48000)*4; i += 4 {
			v := float64(int16(uint16(pcm[i])|uint16(pcm[i+1])<<8)) / 32768
			sum, n = sum+v*v, n+1
		}
		return 10 * math.Log10(sum/float64(n))
	}
	quiet, loud, after := level(1, 1.9), level(3, 3.9), level(5, 5.9)
	t.Logf("quiet %.1f dB, loud %.1f dB, quiet again %.1f dB", quiet, loud, after)
	if d := loud - quiet; d < 4 || d > 16 {
		t.Errorf("they are %.1f dB apart", d)
	}
	if math.Abs(after-quiet) > 1.5 {
		t.Errorf("%.1f dB before the loud part, and %.1f dB after it", quiet, after)
	}
}

// Effects keep their level while somebody speaks.
func TestEffectsDoNotSink(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	// An effect of 3 kHz on the left and right, and a voice of 300 Hz in the
	// middle from 2 to 4 s.
	const effect, voice = "0.01*sin(2*PI*3000*t)", "if(between(t\\,2\\,4)\\,0.1\\,0)*sin(2*PI*300*t)"
	pcm := run(t, "-f", "lavfi", "-i", "aevalsrc='"+effect+"|"+effect+"|"+voice+"|0|0|0':c=5.1:s=48000:d=5",
		"-af", "aresample=48000:async=1000:first_pts=0"+fmt.Sprintf(surround, 30)+",highpass=f=2000:p=2,highpass=f=2000:p=2", "-f", "s16le", "-")
	level := func(from, to float64) float64 {
		sum, n := 0.0, 0
		for i := int(from*48000) * 4; i < int(to*48000)*4; i += 4 {
			v := float64(int16(uint16(pcm[i])|uint16(pcm[i+1])<<8)) / 32768
			sum, n = sum+v*v, n+1
		}
		return 10 * math.Log10(sum/float64(n))
	}
	alone, under := level(1, 1.9), level(3, 3.9)
	t.Logf("effect alone %.1f dB, under a voice %.1f dB", alone, under)
	if math.Abs(alone-under) > 1 {
		t.Errorf("the effect goes from %.1f to %.1f dB when somebody speaks", alone, under)
	}
}

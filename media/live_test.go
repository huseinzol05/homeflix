package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLive(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	src := filepath.Join(t.TempDir(), "sync.mkv")
	run(t, "-f", "lavfi", "-i", `color=black:s=640x360:r=24000/1001:d=41,drawbox=c=white:t=fill:enable='lt(mod(t\,5)\,0.1)'`,
		"-f", "lavfi", "-i", `aevalsrc='if(lt(mod(t\,5)\,0.1)\,sin(2*PI*1000*t)\,0)':s=48000:d=41`,
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-c:a", "aac", src)
	m, err := Probe(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	// The flash can only start on a frame, so the original is a little off too.
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	original := beepAfterFlash(t, b) * 1000
	for _, c := range []struct {
		name  string
		start float64
		order []float64 // where to read first, as parts of the file
		codec string
	}{{"front to back", 0, nil, "hevc"}, {"with skips", 21, []float64{0.999, 0.5, 0.52, 0.2, 0.8, 0.1}, "hevc"}, {"for a browser", 21, []float64{0.999, 0.5, 0.2}, "h264"}} {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		dir := t.TempDir()
		l, err := NewLive(ctx, m, 0, 1920, c.start, dir, c.codec == "h264")
		if err != nil {
			t.Fatal(err)
		}
		f := l.Open(ctx)
		size, _ := f.Seek(0, io.SeekEnd)
		parts := map[int64][]byte{}
		for _, at := range c.order {
			b := make([]byte, 300<<10)
			from, _ := f.Seek(int64(at*float64(size)), io.SeekStart)
			n, err := io.ReadFull(f, b)
			if err != nil && err != io.ErrUnexpectedEOF {
				t.Fatal(err)
			}
			parts[from] = b[:n]
		}
		f.Seek(0, io.SeekStart)
		all, err := io.ReadAll(f)
		if err != nil || int64(len(all)) != size {
			t.Fatalf("%s: read %d of %d: %v", c.name, len(all), size, err)
		}
		// The same movie in pieces, as HLS players get it.
		pieces := bytes.Clone(l.Init())
		for k := range strings.Count(string(l.Playlist()), ".m4s") {
			b, err := l.Piece(ctx, k)
			if err != nil {
				t.Fatal(err)
			}
			pieces = append(pieces, b...)
		}
		hls := filepath.Join(t.TempDir(), "hls.mp4")
		os.WriteFile(hls, pieces, 0o600)
		n, _ := exec.Command("ffprobe", "-v", "error", "-count_packets", "-select_streams", "v", "-show_entries", "stream=nb_read_packets", "-of", "csv=p=0", hls).Output()
		if got, _ := strconv.Atoi(strings.TrimSpace(string(n))); got < 41*24000/1001-1 || got > 41*24000/1001+1 {
			t.Errorf("%s: %q frames in the pieces", c.name, n)
		}
		for at, b := range parts {
			if !bytes.Equal(all[at:at+int64(len(b))], b) {
				t.Errorf("%s: the same place in the file must always read the same", c.name)
			}
		}
		out := filepath.Join(t.TempDir(), "out.mp4")
		os.WriteFile(out, all, 0o600)
		if b, err := exec.Command("ffmpeg", "-nostdin", "-v", "warning", "-i", out, "-f", "null", "-").CombinedOutput(); err != nil || len(b) > 0 {
			t.Errorf("%s: %v %s", c.name, err, b)
		}
		codec, _ := exec.Command("ffprobe", "-v", "error", "-select_streams", "v", "-show_entries", "stream=codec_name", "-of", "csv=p=0", out).Output()
		if got := strings.TrimSpace(string(codec)); got != c.codec {
			t.Errorf("%s: the picture is %s", c.name, got)
		}
		// Every frame has to be there once, evenly.
		p, _ := exec.Command("ffprobe", "-v", "error", "-select_streams", "v", "-show_entries", "packet=pts_time", "-of", "csv=p=0", out).Output()
		times := strings.Fields(string(p))
		if want := 41 * 24000 / 1001; len(times) < want-1 || len(times) > want+1 {
			t.Errorf("%s: %d frames, not %d", c.name, len(times), want)
		}
		last := -1.0
		for i, s := range times {
			at, err := strconv.ParseFloat(s, 64)
			if err != nil {
				t.Fatal(err)
			}
			if i > 0 && math.Abs(at-last-1001.0/24000) > 0.0005 {
				t.Errorf("%s: frame %d comes %.4f s after the one before", c.name, i, at-last)
			}
			last = at
		}
		gap := beepAfterFlash(t, all)*1000 - original
		t.Logf("%s: sound moved %.1f ms (original %.1f)", c.name, gap, original)
		if math.Abs(gap) > 15 {
			t.Errorf("%s: sound is %.1f ms off", c.name, gap)
		}
		f.Close()
		l.Close()
		if left, _ := os.ReadDir(dir); len(left) > 0 {
			t.Error("Close must delete the pieces")
		}
	}
}

// Each piece must start where the index says, with its sound just before the
// picture, or a TV gets stuck when it skips to it.
func TestLivePieces(t *testing.T) {
	for name, late := range map[string]string{"sound": "0", "sound starts later": "5"} {
		t.Run(name, func(t *testing.T) {
			src := filepath.Join(t.TempDir(), "in.mkv")
			run(t, "-f", "lavfi", "-i", "testsrc=size=320x180:rate=24000/1001:duration=16", "-itsoffset", late, "-f", "lavfi", "-i", "sine=duration=9",
				"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", src)
			ctx := context.Background()
			m, err := Probe(ctx, src)
			if err != nil {
				t.Fatal(err)
			}
			for _, start := range []float64{0, 7} {
				l, err := NewLive(ctx, m, 0, 320, start, t.TempDir(), false)
				if err != nil {
					t.Fatal(err)
				}
				defer l.Close()
				for k := int(start / l.length()); k < 5; k++ {
					f, n, err := l.wait(ctx, k)
					if err != nil || n == 0 {
						t.Fatal(k, n, err)
					}
					b := make([]byte, n)
					f.ReadAt(b, 0)
					f.Close()
					var video, audio float64
					l.tracks(b[:binary.BigEndian.Uint32(b)], func(scale float64, picture bool, tfdt, _ []byte) {
						at := float64(binary.BigEndian.Uint64(tfdt[4:])) / scale
						if picture {
							video = at
						} else {
							audio = at
						}
					})
					if want := float64(k)*l.length() + shift; math.Abs(video-want) > 0.001 {
						t.Errorf("from %v: the picture of piece %d starts at %.4f, not %.4f", start, k, video, want)
					}
					if k > 1 && (audio > video || audio < video-0.05) {
						t.Errorf("from %v: the sound of piece %d starts at %.4f, the picture at %.4f", start, k, audio, video)
					}
				}
			}
		})
	}
}

// Readers far apart, more than there are conversions, must all get their part.
func TestLiveManyReaders(t *testing.T) {
	src := filepath.Join(t.TempDir(), "in.mkv")
	run(t, "-f", "lavfi", "-i", "testsrc=size=320x180:rate=24:duration=240", "-f", "lavfi", "-i", "sine=duration=240",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-c:a", "aac", src)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	m, err := Probe(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	l, err := NewLive(ctx, m, 0, 320, 0, t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	errs := make(chan error)
	for _, k := range []int{20, 45, 70, 95, 110} {
		go func() {
			for i := range 4 {
				f, n, err := l.wait(ctx, k+i)
				if err != nil || n == 0 {
					errs <- fmt.Errorf("piece %d: %d %v", k+i, n, err)
					return
				}
				f.Close()
			}
			errs <- nil
		}()
	}
	for range 5 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
}

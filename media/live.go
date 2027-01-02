package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Live is a movie that is converted while it is watched, but looks like a
// finished MP4 file to the TV, so that its remote can skip to any point.
//
// The file is a header, an index and pieces of about two seconds. The index
// needs the size of every piece before any is converted, so each gets the same
// room, and what a piece does not use is padding. A piece is converted when the
// TV asks for its part of the file, along with the ones after it.
type Live struct {
	m            *Movie
	syncMS       int
	width        int
	browser      bool // H.264, which all browsers play, and not HEVC
	dir          string
	frames       int // in each piece
	count        int // of pieces
	room, size   int64
	ctx          context.Context
	cancel       context.CancelFunc
	wg           sync.WaitGroup
	mu           sync.Mutex
	change       *sync.Cond
	head         []byte
	init         int     // how much of head comes before the index
	video, audio float64 // time scales
	have         map[int]int64
	runs         []*liveRun
	err          error
}

// liveRun is one ffmpeg, converting from one piece onwards.
type liveRun struct {
	next, wanted int
	waiting      int // readers that need its next pieces
	cancel       context.CancelFunc
}

const (
	ahead    = 12      // pieces to convert before the TV asks
	keep     = 150     // pieces to keep on the disk
	liveTail = 1 << 20 // padding at the end, which players look at first

	// lead is how much earlier the sound of a piece starts than its picture, in
	// seconds: at most one packet of sound. A player that skips to a piece takes
	// the last packet before the picture. If that one is not in the piece it
	// takes one from before the skip, and then drops all sound and picture until
	// its clock has caught up.
	lead = 1024. / 48000

	// shift is how much later than in the movie everything is in the file. ffmpeg
	// moves the picture by another packet, to make room for the one that gets the
	// sound going.
	shift = 2 * lead
)

// NewLive prepares a movie to be read from start, in seconds. Its pieces are
// kept in a new folder below dir until Close. browser makes it H.264, which all
// browsers play.
func NewLive(ctx context.Context, m *Movie, syncMS, width int, start float64, dir string, browser bool) (*Live, error) {
	if m.FPS < 5 || m.FPS > 120 || m.Duration < 1 {
		return nil, errors.New("the frame rate is not known")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(dir, "live-")
	if err != nil {
		return nil, err
	}
	l := &Live{m: m, syncMS: syncMS, width: width, browser: browser, dir: dir, frames: 48, have: map[int]int64{}}
	if m.FPS > 31 {
		l.frames = 120
	}
	l.change = sync.NewCond(&l.mu)
	l.ctx, l.cancel = context.WithCancel(context.Background())
	l.count = int(math.Ceil(m.Duration / l.length()))
	l.room = int64(float64(bitRate(min(width, m.Width)))/8*l.length()*2.25) + 200<<10
	stop := context.AfterFunc(ctx, l.wake)
	defer stop()
	l.mu.Lock()
	defer l.mu.Unlock()
	first := min(int(start/l.length()), l.count-1)
	l.run(0) // every player reads the beginning first
	if first > 0 {
		l.run(first)
	}
	for l.head == nil && l.err == nil && ctx.Err() == nil {
		l.change.Wait()
	}
	if l.err != nil || ctx.Err() != nil {
		err := errors.Join(l.err, ctx.Err())
		go l.Close()
		return nil, err
	}
	l.size = int64(len(l.head)) + int64(l.count)*l.room + liveTail
	return l, nil
}

// length is how long a piece is, in seconds.
func (l *Live) length() float64 { return float64(l.frames) / l.m.FPS }

func (l *Live) wake() { l.mu.Lock(); l.change.Broadcast(); l.mu.Unlock() }

// Close stops converting and deletes the pieces.
func (l *Live) Close() {
	l.cancel()
	l.wake()
	l.wg.Wait()
	os.RemoveAll(l.dir)
}

func (l *Live) args(k int, rate int) []string {
	a := append([]string{"-nostdin", "-v", "error"}, encode(l.m, float64(k)*l.length(), float64(l.syncMS)/1000+lead, l.width, "-hwaccel", "videotoolbox")...)
	for i := range a {
		switch a[i] {
		case "-vf": // every piece must have the same number of frames
			a[i+1] = "fps=" + l.m.Rate + ":start_time=0," + a[i+1]
		case "-g":
			a[i+1] = fmt.Sprint(l.frames)
		case "-b:v":
			if rate > 0 {
				a[i+1] = fmt.Sprint(rate)
			}
		case "-c:v":
			if l.browser {
				a[i+1] = "h264_videotoolbox"
			}
		case "-tag:v":
			if l.browser {
				a[i+1] = "avc1"
			}
		}
	}
	if rate > 0 { // one piece only
		a = append(a, "-frames:v", fmt.Sprint(l.frames), "-t", seconds(l.length()))
	}
	return append(a, "-movflags", "frag_keyframe+empty_moov+default_base_moof", "-f", "mp4", "pipe:1")
}

// run starts converting at piece k, in place of the conversion that was asked
// for longest ago. It does not when readers wait for both. l.mu must be held.
func (l *Live) run(k int) bool {
	if len(l.runs) > 1 {
		i := 0
		for i < len(l.runs) && l.runs[i].waiting > 0 {
			i++
		}
		if i == len(l.runs) {
			return false
		}
		l.runs[i].cancel()
		l.runs = append(l.runs[:i:i], l.runs[i+1:]...)
	}
	ctx, cancel := context.WithCancel(l.ctx)
	r := &liveRun{next: k, wanted: k, cancel: cancel}
	l.runs = append(l.runs, r)
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		defer cancel()
		err := l.convert(ctx, r)
		l.mu.Lock()
		defer l.mu.Unlock()
		for i := range l.runs {
			if l.runs[i] == r {
				l.runs = append(l.runs[:i:i], l.runs[i+1:]...)
				break
			}
		}
		if err != nil && ctx.Err() == nil {
			l.err = err
		}
		l.change.Broadcast()
	}()
	return true
}

func (l *Live) convert(ctx context.Context, r *liveRun) error {
	first := r.next
	err := l.ffmpeg(ctx, l.args(first, 0), first, func(k, frames int, b []byte) (bool, error) {
		if k >= l.count {
			return false, nil
		}
		for rate := bitRate(l.width) / 2; int64(len(b)) > l.room-8; rate /= 2 {
			if rate < 200_000 {
				return false, errors.New("a piece does not fit")
			}
			if err := l.ffmpeg(ctx, l.args(k, rate), k, func(_, _ int, smaller []byte) (bool, error) { b = smaller; return false, nil }); err != nil {
				return false, err
			}
		}
		tmp, err := os.CreateTemp(l.dir, "new-")
		if err != nil {
			return false, err
		}
		_, err = tmp.Write(b)
		if err := errors.Join(err, tmp.Close()); err != nil {
			os.Remove(tmp.Name())
			return false, err
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		// Two conversions never make exactly the same bytes, and a reader may be
		// in the middle of a piece: the first one stays.
		if _, done := l.have[k]; done || ctx.Err() != nil {
			os.Remove(tmp.Name())
			return false, nil
		}
		if err := os.Rename(tmp.Name(), l.piece(k)); err != nil {
			return false, err
		}
		l.have[k] = int64(len(b))
		l.forget(r.wanted)
		r.next = k + 1
		l.change.Broadcast()
		for ctx.Err() == nil && r.next > r.wanted+ahead {
			l.change.Wait()
		}
		_, done := l.have[r.next]
		return ctx.Err() == nil && !done, nil
	})
	if err != nil || ctx.Err() != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, done := l.have[r.next]; !done { // the picture ends before the movie's length
		for k := r.next; k < l.count; k++ {
			l.have[k] = 0
		}
	}
	return nil
}

// forget deletes a piece far from k when there are many. l.mu must be held.
func (l *Live) forget(k int) {
	far, n := -1, 0
	for i, size := range l.have {
		if size > 0 && i > 0 {
			if n++; far < 0 || abs(i-k) > abs(far-k) {
				far = i
			}
		}
	}
	if n > keep {
		delete(l.have, far)
		os.Remove(l.piece(far))
	}
}

func abs(i int) int { return max(i, -i) }

func (l *Live) piece(k int) string { return filepath.Join(l.dir, fmt.Sprint(k)) }

// ffmpeg runs one conversion and hands over its pieces, numbered from k, until
// each says to stop.
func (l *Live) ffmpeg(ctx context.Context, args []string, k int, each func(k, frames int, b []byte) (more bool, err error)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	var stderr strings.Builder
	cmd.Stderr, cmd.WaitDelay = &stderr, 2*time.Second
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	var ftyp, moof []byte
	short, moved := false, 0.0
	for n := 0; ; {
		kind, b, err := readBox(out)
		if err != nil {
			if err != io.EOF {
				cancel() // it may still be writing
			}
			if e := cmd.Wait(); e != nil && err == io.EOF {
				return fmt.Errorf("ffmpeg: %w: %s", e, strings.TrimSpace(stderr.String()))
			}
			if err != io.EOF {
				return err
			}
			return nil
		}
		switch kind {
		case "ftyp":
			ftyp = b
		case "moov":
			l.header(append(ftyp, b...), len(ftyp))
		case "moof":
			moof = b
		case "mdat":
			if short {
				cancel()
				cmd.Wait()
				return errors.New("the frames are not even")
			}
			if n == 0 {
				moved = l.even(moof)
			}
			frames := l.place(moof, k, k+n, lead-moved)
			short = frames != l.frames
			more, err := each(k+n, frames, append(moof, b...))
			if err != nil || !more {
				cancel()
				cmd.Wait()
				return err
			}
			n++
		}
	}
}

func readBox(r io.Reader) (kind string, b []byte, err error) {
	b = make([]byte, 8)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", nil, err
	}
	n := binary.BigEndian.Uint32(b)
	if n < 8 || n > 256<<20 {
		return "", nil, errors.New("ffmpeg wrote a piece of an unexpected size")
	}
	b = append(b, make([]byte, n-8)...)
	_, err = io.ReadFull(r, b[8:])
	return string(b[4:8]), b, err
}

// header keeps the first conversion's header, with the length and an index.
func (l *Live) header(b []byte, moov int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.head != nil {
		return
	}
	setLength(b[moov:], l.m.Duration)
	scales := []float64{}
	each(b[moov+8:], func(kind string, b []byte) {
		if kind == "trak" {
			each(b, func(kind string, b []byte) {
				if kind == "mdia" {
					each(b, func(kind string, b []byte) {
						if kind == "mdhd" && b[0] == 0 {
							scales = append(scales, float64(binary.BigEndian.Uint32(b[12:])))
						}
					})
				}
			})
		}
	})
	if len(scales) == 0 {
		l.err = errors.New("ffmpeg wrote no picture")
		l.change.Broadcast()
		return
	}
	l.video = scales[0]
	if len(scales) > 1 {
		l.audio = scales[1]
	}
	be := binary.BigEndian
	index := func(track int, scale float64, after int) []byte {
		x := be.AppendUint32(nil, uint32(32+12*l.count))
		x = append(x, "sidx\x00\x00\x00\x00"...)
		x = be.AppendUint32(x, uint32(track))
		x = be.AppendUint32(x, uint32(scale))
		x = be.AppendUint32(x, uint32(math.Round(shift*scale)))
		x = be.AppendUint32(x, uint32(after)) // bytes between this index and the pieces
		x = append(x, 0, 0)
		x = be.AppendUint16(x, uint16(l.count))
		for k := range l.count {
			size, from, to := l.room, l.at(k, scale), l.at(k+1, scale)
			if k == l.count-1 {
				size, to = size+liveTail, uint64(l.m.Duration*scale)
			}
			x = be.AppendUint32(x, uint32(size))
			x = be.AppendUint32(x, uint32(max(to, from+1)-from))
			x = be.AppendUint32(x, 0x90000000) // starts with a key frame
		}
		return x
	}
	// Without an index for the sound, a player that skips far looks for it at
	// the wrong place.
	x := []byte(nil)
	if l.audio > 0 && os.Getenv("NOAUDIOIDX") == "" {
		x = index(2, l.audio, 0)
	}
	x = append(index(1, l.video, len(x)), x...)
	l.init, l.head = len(b), append(b, x...)
	l.change.Broadcast()
}

// at is where piece k starts on a clock.
func (l *Live) at(k int, scale float64) uint64 {
	return uint64(math.Round(float64(k) * l.length() * scale))
}

// tracks calls f for each track of a piece.
func (l *Live) tracks(moof []byte, f func(scale float64, picture bool, tfdt, trun []byte)) {
	l.mu.Lock()
	video, audio := l.video, l.audio
	l.mu.Unlock()
	each(moof[8:], func(kind string, b []byte) {
		if kind != "traf" {
			return
		}
		scale, picture, tfdt, trun := audio, false, []byte(nil), []byte(nil)
		each(b, func(kind string, b []byte) {
			switch {
			case kind == "tfhd" && binary.BigEndian.Uint32(b[4:]) == 1:
				scale, picture = video, true
			case kind == "tfdt":
				tfdt = b
			case kind == "trun" && trun == nil:
				trun = b
			}
		})
		if len(tfdt) >= 12 && tfdt[0] == 1 && len(trun) >= 8 {
			f(scale, picture, tfdt, trun)
		}
	})
}

// even undoes what ffmpeg does to the first piece of a conversion with sound:
// it shows the first frame longer, so that the others come later. It returns by
// how many seconds.
func (l *Live) even(moof []byte) (moved float64) {
	be := binary.BigEndian
	l.tracks(moof, func(scale float64, picture bool, tfdt, trun []byte) {
		flags, at, step := be.Uint32(trun)&0xffffff, 8, 0
		for _, f := range []uint32{1, 4} {
			if flags&f != 0 {
				at += 4
			}
		}
		for _, f := range []uint32{0x100, 0x200, 0x400, 0x800} {
			if flags&f != 0 {
				step += 4
			}
		}
		if !picture || flags&0x100 == 0 || be.Uint32(trun[4:]) < 2 || len(trun) < at+step+4 {
			return
		}
		if long, normal := be.Uint32(trun[at:]), be.Uint32(trun[at+step:]); long > normal {
			be.PutUint32(trun[at:], normal)
			be.PutUint64(tfdt[4:], be.Uint64(tfdt[4:])+uint64(long-normal))
			moved = float64(long-normal) / scale
		}
	})
	return moved
}

// place gives a piece its number, and moves it from the clock of its own
// conversion, which started at piece k, to that of the whole movie, and then by
// some seconds more. It returns the number of frames in it.
func (l *Live) place(moof []byte, k, piece int, more float64) (frames int) {
	be := binary.BigEndian
	each(moof[8:], func(kind string, b []byte) {
		if kind == "mfhd" {
			be.PutUint32(b[4:], uint32(piece)+1)
		}
	})
	l.tracks(moof, func(scale float64, picture bool, tfdt, trun []byte) {
		at := int64(be.Uint64(tfdt[4:])+l.at(k, scale)) + int64(math.Round(more*scale))
		if picture { // the sound itself was delayed as much by ffmpeg
			at += int64(math.Round(lead * scale))
			frames = int(be.Uint32(trun[4:]))
		}
		be.PutUint64(tfdt[4:], uint64(max(at, 0)))
	})
	return frames
}

// Playlist lists the pieces for Apple's player, which does not start a file like
// this one but plays the same pieces as HLS.
func (l *Live) Playlist() []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-INDEPENDENT-SEGMENTS\n#EXT-X-MAP:URI=\"init.mp4\"\n", int(math.Ceil(l.length())))
	for k := range l.count {
		fmt.Fprintf(&b, "#EXTINF:%.6f,\n%d.m4s\n", min(l.length(), max(l.m.Duration-float64(k)*l.length(), 0.001)), k)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.Bytes()
}

// Init is the header that goes before the pieces of the playlist.
func (l *Live) Init() []byte { return l.head[:l.init] }

// Piece returns one piece of the playlist, once it is converted.
func (l *Live) Piece(ctx context.Context, k int) ([]byte, error) {
	if k < 0 || k >= l.count {
		return nil, errors.New("no such piece")
	}
	f, size, err := l.wait(ctx, k)
	if err != nil || f == nil { // without a file the picture was over before
		return nil, err
	}
	defer f.Close()
	b := make([]byte, size)
	_, err = io.ReadFull(f, b)
	return b, err
}

// Open returns the movie as a file. Reading waits until the part is converted.
func (l *Live) Open(ctx context.Context) io.ReadSeekCloser { return &liveFile{l: l, ctx: ctx, k: -1} }

type liveFile struct {
	l    *Live
	ctx  context.Context
	at   int64
	k    int // the piece that is open
	f    *os.File
	size int64
}

func (f *liveFile) Close() error {
	if f.f != nil {
		f.f.Close()
	}
	return nil
}

func (f *liveFile) Seek(to int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		to += f.at
	case io.SeekEnd:
		to += f.l.size
	}
	if to < 0 {
		return 0, errors.New("before the start")
	}
	f.at = to
	return to, nil
}

func (f *liveFile) Read(p []byte) (int, error) {
	l, at := f.l, f.at
	if at >= l.size {
		return 0, io.EOF
	}
	n := 0
	if at < int64(len(l.head)) {
		n = copy(p, l.head[at:])
	} else if at -= int64(len(l.head)); at >= int64(l.count)*l.room {
		n = padding(p, at-int64(l.count)*l.room, liveTail)
	} else {
		k := int(at / l.room)
		at %= l.room
		if k != f.k {
			f.Close()
			var err error
			if f.f, f.size, err = l.wait(f.ctx, k); err != nil {
				f.k = -1
				return 0, err
			}
			f.k = k
		}
		if at < f.size {
			var err error
			if n, err = f.f.ReadAt(p[:min(int64(len(p)), f.size-at)], at); n == 0 {
				return 0, err
			}
		} else {
			n = padding(p, at-f.size, l.room-f.size)
		}
	}
	f.at += int64(n)
	return n, nil
}

// padding reads from an empty "free" box of the given size.
func padding(p []byte, at, size int64) int {
	p = p[:min(int64(len(p)), size-at)]
	clear(p)
	if at < 8 {
		var head [8]byte
		binary.BigEndian.PutUint32(head[:], uint32(size))
		copy(head[4:], "free")
		copy(p, head[at:])
	}
	return len(p)
}

// wait returns piece k once it is converted.
func (l *Live) wait(ctx context.Context, k int) (*os.File, int64, error) {
	stop := context.AfterFunc(ctx, l.wake)
	defer stop()
	l.mu.Lock()
	defer l.mu.Unlock()
	var mine *liveRun // the conversion that will make the piece
	on := func(r *liveRun) {
		if r == mine {
			return
		}
		if mine != nil {
			mine.waiting--
		}
		if mine = r; r != nil {
			r.waiting++
		}
		l.change.Broadcast()
	}
	defer on(nil)
	for {
		if err := errors.Join(l.err, ctx.Err(), l.ctx.Err()); err != nil {
			return nil, 0, err
		}
		size, ok := l.have[k]
		var near *liveRun
		for i, r := range l.runs {
			if ok && k < r.next && k >= r.next-keep/2 || !ok && k >= r.next && k <= r.next+ahead {
				near = r
				if k > r.wanted {
					r.wanted = k
					l.change.Broadcast()
				}
				l.runs = append(append(l.runs[:i:i], l.runs[i+1:]...), r)
				break
			}
		}
		if ok {
			if size == 0 {
				return nil, 0, nil
			}
			f, err := os.Open(l.piece(k))
			return f, size, err
		}
		on(near)
		if near == nil && l.run(k) {
			continue
		}
		l.change.Wait()
	}
}

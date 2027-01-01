package media

import (
	"encoding/binary"
	"io"
)

// lengthWriter writes the length of the whole stream into the header that ffmpeg
// leaves without one, as it cannot know it while converting. Without a length
// the TV works it out again with every piece that arrives, and stutters.
type lengthWriter struct {
	w       io.Writer
	seconds float64
	head    []byte
	done    bool
}

func (l *lengthWriter) Write(p []byte) (int, error) {
	if l.done {
		return l.w.Write(p)
	}
	l.head = append(l.head, p...)
	for at := 0; at+8 <= len(l.head); {
		size := int(binary.BigEndian.Uint32(l.head[at:]))
		kind := string(l.head[at+4 : at+8])
		if size < 8 || size > 16<<20 {
			return len(p), l.flush() // not what ffmpeg writes; leave it alone
		}
		if at+size > len(l.head) {
			return len(p), nil
		}
		if kind == "moov" {
			setLength(l.head[at:at+size], l.seconds)
			return len(p), l.flush()
		}
		at += size
	}
	return len(p), nil
}

func (l *lengthWriter) flush() error {
	l.done = true
	_, err := l.w.Write(l.head)
	l.head = nil
	return err
}

// setLength fills in the durations of a moov box and its tracks.
func setLength(moov []byte, seconds float64) {
	scale := uint32(1000) // of the whole movie; tracks give their place in it
	each(moov[8:], func(kind string, b []byte) {
		switch kind {
		case "mvhd":
			scale = setDuration(b, 12, 0, seconds)
		case "trak":
			each(b, func(kind string, b []byte) {
				switch kind {
				case "tkhd":
					setDuration(b, 0, scale, seconds)
				case "mdia":
					each(b, func(kind string, b []byte) {
						if kind == "mdhd" {
							setDuration(b, 12, 0, seconds)
						}
					})
				}
			})
		}
	})
}

func each(b []byte, f func(kind string, body []byte)) {
	for len(b) >= 8 {
		size := int(binary.BigEndian.Uint32(b))
		if size < 8 || size > len(b) {
			return
		}
		f(string(b[4:8]), b[8:size])
		b = b[size:]
	}
}

// setDuration writes into the body of an mvhd, mdhd (time scale at 12, duration
// at 16) or tkhd (duration at 20, in the movie's scale). Version 1 boxes have
// wider dates and durations.
func setDuration(b []byte, scaleAt int, scale uint32, seconds float64) uint32 {
	if len(b) < 24 {
		return scale
	}
	at, wide := 20, b[0] == 1
	if wide {
		at = 28
	}
	if scaleAt > 0 {
		if at -= 4; wide {
			scaleAt += 8
		}
	}
	if len(b) < at+4 || wide && len(b) < at+8 {
		return scale
	}
	if scaleAt > 0 {
		scale = binary.BigEndian.Uint32(b[scaleAt:])
	}
	if d := seconds * float64(scale); wide {
		binary.BigEndian.PutUint64(b[at:], uint64(d))
	} else if d < 1<<32-1 {
		binary.BigEndian.PutUint32(b[at:], uint32(d))
	}
	return scale
}

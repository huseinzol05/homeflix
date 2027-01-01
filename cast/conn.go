// Package cast is a small Google Cast (CASTV2) client: it opens the TV's
// Default Media Receiver, loads a URL and controls playback.
package cast

import (
	"bufio"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

const (
	nsConnection = "urn:x-cast:com.google.cast.tp.connection"
	nsHeartbeat  = "urn:x-cast:com.google.cast.tp.heartbeat"
	nsReceiver   = "urn:x-cast:com.google.cast.receiver"
	nsMedia      = "urn:x-cast:com.google.cast.media"

	maxMessage = 1 << 20
)

// message is the CastMessage protobuf, which has too few fields to need a
// protobuf library.
type message struct {
	source, dest, namespace, payload string
}

func appendString(b []byte, field int, s string) []byte {
	b = append(b, byte(field<<3|2))
	b = binary.AppendUvarint(b, uint64(len(s)))
	return append(b, s...)
}

func (m message) marshal() []byte {
	b := []byte{1 << 3, 0} // protocol_version = CASTV2_1_0
	b = appendString(b, 2, m.source)
	b = appendString(b, 3, m.dest)
	b = appendString(b, 4, m.namespace)
	b = append(b, 5<<3, 0) // payload_type = STRING
	return appendString(b, 6, m.payload)
}

func unmarshal(b []byte) (message, error) {
	var m message
	bad := errors.New("cast: malformed message")
	for len(b) > 0 {
		tag, n := binary.Uvarint(b)
		if n <= 0 {
			return m, bad
		}
		b = b[n:]
		v, n := binary.Uvarint(b)
		if n <= 0 {
			return m, bad
		}
		b = b[n:]
		switch tag & 7 {
		case 0:
		case 2:
			if v > uint64(len(b)) {
				return m, bad
			}
			s := string(b[:v])
			b = b[v:]
			switch tag >> 3 {
			case 2:
				m.source = s
			case 3:
				m.dest = s
			case 4:
				m.namespace = s
			case 6:
				m.payload = s
			}
		default:
			return m, bad
		}
	}
	return m, nil
}

func dial(addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 4 * time.Second}
	// Cast devices use self-signed certificates.
	return tls.DialWithDialer(d, "tcp", addr, &tls.Config{InsecureSkipVerify: true})
}

func writeMessage(w io.Writer, m message) error {
	body := m.marshal()
	frame := binary.BigEndian.AppendUint32(make([]byte, 0, 4+len(body)), uint32(len(body)))
	_, err := w.Write(append(frame, body...))
	return err
}

func readMessage(r *bufio.Reader) (message, error) {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return message{}, err
	}
	n := binary.BigEndian.Uint32(head[:])
	if n > maxMessage {
		return message{}, fmt.Errorf("cast: message of %d bytes is too long", n)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return message{}, err
	}
	return unmarshal(body)
}

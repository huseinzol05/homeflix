package cast

import (
	"bufio"
	"bytes"
	"testing"
)

func TestMessageRoundTrip(t *testing.T) {
	in := message{"sender-0", "receiver-0", nsReceiver, `{"type":"GET_STATUS","note":"` + string(bytes.Repeat([]byte("x"), 300)) + `"}`}
	var b bytes.Buffer
	if err := writeMessage(&b, in); err != nil {
		t.Fatal(err)
	}
	out, err := readMessage(bufio.NewReader(&b))
	if err != nil || out != in {
		t.Fatalf("got %+v, %v", out, err)
	}
}

func TestBadMessages(t *testing.T) {
	good := message{"a", "b", "c", "d"}.marshal()
	for i := range good {
		unmarshal(good[:i]) // must not panic
	}
	if _, err := readMessage(bufio.NewReader(bytes.NewReader([]byte{255, 255, 255, 255}))); err == nil {
		t.Error("a 4 GB message must be refused")
	}
}

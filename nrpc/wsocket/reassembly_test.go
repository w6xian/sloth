package wsocket

import (
	"bytes"
	"io"
	"testing"

	"github.com/w6xian/sloth/v4/decoder/frame"
)

type fragmentReader struct {
	frames [][]byte
}

func (r *fragmentReader) ReadMessage() (int, []byte, error) {
	if len(r.frames) == 0 {
		return 0, nil, io.EOF
	}
	b := r.frames[0]
	r.frames = r.frames[1:]
	return TextMessage, b, nil
}

func TestReceiveMessageChecksFragmentSequence(t *testing.T) {
	first := (&frame.DataSlice{P: TextMessage, N: "01", T: 3, S: 3, D: []byte("a")}).Bytes()
	last := (&frame.DataSlice{P: TextMessage, N: "01", T: 3, I: 2, S: 3, D: []byte("bc")}).Bytes()
	if data, err := receiveMessage(&fragmentReader{frames: [][]byte{last}}, TextMessage, first); err == nil {
		t.Fatalf("accepted message with a missing fragment: %q", data)
	}
}

func TestReceiveMessageRejectsLengthMismatch(t *testing.T) {
	first := (&frame.DataSlice{P: TextMessage, N: "01", T: 1, S: 1, D: []byte("ab")}).Bytes()
	if data, err := receiveMessage(&fragmentReader{}, TextMessage, first); err == nil {
		t.Fatalf("accepted message with mismatched length: %q", data)
	}
}

func TestReceiveMessagePreservesRawJSON(t *testing.T) {
	raw := []byte(`{"message":"hello"}`)
	if data, err := receiveMessage(&fragmentReader{}, TextMessage, raw); err != nil || !bytes.Equal(data, raw) {
		t.Fatalf("raw JSON: %q, %v", data, err)
	}
}

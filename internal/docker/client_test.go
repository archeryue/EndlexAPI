package docker

import (
	"encoding/binary"
	"testing"
)

func frame(stream byte, s string) []byte {
	h := make([]byte, 8)
	h[0] = stream
	binary.BigEndian.PutUint32(h[4:], uint32(len(s)))
	return append(h, s...)
}

func TestDemux(t *testing.T) {
	b := append(frame(1, "out line\n"), frame(2, "err line\n")...)
	if got := Demux(b); got != "out line\nerr line\n" {
		t.Fatalf("%q", got)
	}
	if got := Demux(frame(1, "short")[:10]); got != "sh" {
		t.Fatalf("truncated frame: %q", got)
	}
}

func TestLineWriter(t *testing.T) {
	var got []string
	w := NewLineWriter(func(l string) { got = append(got, l) })
	w.Write([]byte("a\nb"))
	w.Write([]byte("c\nd"))
	w.Flush()
	if len(got) != 3 || got[0] != "a" || got[1] != "bc" || got[2] != "d" {
		t.Fatalf("%q", got)
	}
}

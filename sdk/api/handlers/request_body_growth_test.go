package handlers

import (
	"bytes"
	"io"
	"testing"
)

func TestLargeBodyIsReadWithoutRepeatedCopies(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), 25<<20)
	allocated := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			if out, errRead := readAllWithContentLengthHint(bytes.NewReader(payload), int64(len(payload)), 0); errRead != nil || len(out) != len(payload) {
				b.Fatalf("read %d bytes: %v", len(out), errRead)
			}
		}
	}).AllocedBytesPerOp()
	if limit := int64(2 * len(payload)); allocated > limit {
		t.Fatalf("allocated %d bytes for a body of %d, want at most %d", allocated, len(payload), limit)
	}
}

func TestAnnouncedLengthDoesNotAllocateAhead(t *testing.T) {
	short := bytes.Repeat([]byte("x"), 100)
	out, errRead := readAllWithContentLengthHint(io.LimitReader(bytes.NewReader(short), 100), 1<<40, 0)
	if errRead != nil || !bytes.Equal(out, short) {
		t.Fatalf("read %d bytes: %v", len(out), errRead)
	}
	if cap(out) > maxRequestBodyPreallocBytes+1 {
		t.Fatalf("a client that announced 1 TiB got a buffer of %d bytes", cap(out))
	}
	// A body may also be longer than announced.
	long := bytes.Repeat([]byte("y"), 5000)
	if out, errRead = readAllWithContentLengthHint(bytes.NewReader(long), 100, 0); errRead != nil || !bytes.Equal(out, long) {
		t.Fatalf("read %d of %d bytes: %v", len(out), len(long), errRead)
	}
}

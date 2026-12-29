package logging

import (
	"testing"
	"time"
)

func TestSharedRequestBodyIsReferencedUpToTheLimit(t *testing.T) {
	capture := NewDeferredAPICapture()
	var captured []byte
	var truncated bool
	record := func(body []byte) {
		capture.RecordSharedRequestRenderer(body, func(_ int, _ time.Time, capturedBody []byte, _, bodyTruncated bool) DeferredAPIRequestRenderer {
			captured, truncated = capturedBody, bodyTruncated
			return nil
		})
	}
	body := make([]byte, MaxDeferredAPIRequestBodyBytes-10)
	record(body)
	if len(captured) != len(body) || &captured[0] != &body[0] || truncated {
		t.Fatalf("captured %d bytes, truncated = %v, want a reference to all %d", len(captured), truncated, len(body))
	}
	record(body)
	if len(captured) != 10 || cap(captured) != 10 || !truncated {
		t.Fatalf("captured %d bytes, truncated = %v, want the last 10 bytes of the budget", len(captured), truncated)
	}
}

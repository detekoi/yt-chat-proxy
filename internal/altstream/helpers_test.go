package altstream

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

// fastTimings keeps every delay tiny so tests run in milliseconds.
func fastTimings() Timings {
	t := DefaultTimings()
	t.ConnectInterval = 0
	t.RequestInterval = 0
	t.BackoffMin = 5 * time.Millisecond
	t.BackoffMax = 20 * time.Millisecond
	t.AuthBackoffMin = 10 * time.Millisecond
	t.AuthBackoffMax = 20 * time.Millisecond
	t.RateLimitBackoff = 10 * time.Millisecond
	t.StableAfter = time.Hour
	t.ConnectTimeout = 2 * time.Second
	t.StallTimeout = 5 * time.Second
	t.DirectoryInterval = time.Hour
	t.DirectoryMinGap = 0
	t.DeliveryTimeout = 2 * time.Second
	t.DeliveryBackoffMin = 2 * time.Millisecond
	t.DeliveryBackoffMax = 10 * time.Millisecond
	t.QueueSize = 100
	return t
}

// waitFor polls cond until it is true or the deadline passes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// sseWrite writes one SSE block and flushes.
func sseWrite(w http.ResponseWriter, format string, args ...any) {
	fmt.Fprintf(w, format, args...)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// sseHeaders matches what AltStream sends (confirmed live).
func sseHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

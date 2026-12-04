package altstream

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type received struct {
	header http.Header
	body   []byte
}

type webhookRecorder struct {
	mu   sync.Mutex
	reqs []received
}

func (wr *webhookRecorder) add(r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	wr.mu.Lock()
	wr.reqs = append(wr.reqs, received{header: r.Header.Clone(), body: body})
	wr.mu.Unlock()
}

func (wr *webhookRecorder) all() []received {
	wr.mu.Lock()
	defer wr.mu.Unlock()
	return append([]received(nil), wr.reqs...)
}

func mustEnvelope(t *testing.T, id, typ, channel, event string) Envelope {
	t.Helper()
	env, err := buildEnvelope(id, typ, channel, json.RawMessage(event), time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func startDispatcher(t *testing.T, callbacks map[string]string, tm Timings) *Dispatcher {
	t.Helper()
	d := newDispatcher("webhook-secret", callbacks, nil, tm)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	d.Start(ctx)
	return d
}

func TestEnvelopeShapeAndSignature(t *testing.T) {
	rec := &webhookRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	d := startDispatcher(t, map[string]string{ConsumerSage: srv.URL}, fastTimings())
	event := `{"id":"10492819","type":"message","author":{"displayName":"Viewer<One>"},"message":{"text":"a & b"}}`
	d.Enqueue(ConsumerSage, mustEnvelope(t, "as:elouyn:message:10492819", "message", "elouyn", event))
	waitFor(t, "delivery", func() bool { return len(rec.all()) == 1 })

	got := rec.all()[0]
	if ct := got.header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("content type %q", ct)
	}
	id := got.header.Get(HeaderEventID)
	ts := got.header.Get(HeaderTimestamp)
	if id != "as:elouyn:message:10492819" {
		t.Errorf("event id header %q", id)
	}
	if _, err := time.Parse(time.RFC3339, ts); err != nil {
		t.Errorf("timestamp %q is not RFC3339: %v", ts, err)
	}
	mac := hmac.New(sha256.New, []byte("webhook-secret"))
	mac.Write([]byte(id + ts))
	mac.Write(got.body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if sig := got.header.Get(HeaderSignature); sig != want {
		t.Errorf("signature mismatch: got %q want %q", sig, want)
	}

	var body struct {
		ID       string          `json:"id"`
		Platform string          `json:"platform"`
		Type     string          `json:"type"`
		Channel  map[string]any  `json:"channel"`
		Event    json.RawMessage `json:"event"`
		SentAt   string          `json:"sentAt"`
	}
	if err := json.Unmarshal(got.body, &body); err != nil {
		t.Fatalf("body not JSON: %v", err)
	}
	if body.ID != id || body.Platform != "altstream" || body.Type != "message" || body.Channel["login"] != "elouyn" || body.SentAt != "2026-11-02T12:00:00Z" {
		t.Errorf("unexpected envelope: %s", got.body)
	}
	if string(body.Event) != event {
		t.Errorf("event not forwarded as is:\n got %s\nwant %s", body.Event, event)
	}
}

func TestDeliveryRetriesOn5xxAnd429(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	d := startDispatcher(t, map[string]string{ConsumerTTS: srv.URL}, fastTimings())
	d.Enqueue(ConsumerTTS, mustEnvelope(t, "as:c:message:1", "message", "c", `{}`))
	waitFor(t, "delivered", func() bool {
		st := d.Snapshot()
		return len(st) == 1 && st[0].Delivered == 1
	})
	if calls.Load() != 3 {
		t.Errorf("expected 3 attempts, got %d", calls.Load())
	}
}

func TestDeliveryNoRetryOn4xxAndGivesUpAfterMaxAttempts(t *testing.T) {
	var calls400, calls500 atomic.Int32
	srv400 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls400.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv400.Close()
	srv500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls500.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv500.Close()

	tm := fastTimings()
	d := startDispatcher(t, map[string]string{ConsumerSage: srv400.URL, ConsumerTTS: srv500.URL}, tm)
	d.Enqueue(ConsumerSage, mustEnvelope(t, "as:c:message:1", "message", "c", `{}`))
	d.Enqueue(ConsumerTTS, mustEnvelope(t, "as:c:message:1", "message", "c", `{}`))
	waitFor(t, "both failed", func() bool {
		st := d.Snapshot()
		return len(st) == 2 && st[0].Failed == 1 && st[1].Failed == 1
	})
	if calls400.Load() != 1 {
		t.Errorf("4xx must not be retried, got %d attempts", calls400.Load())
	}
	if int(calls500.Load()) != tm.DeliveryAttempts {
		t.Errorf("expected %d attempts on 5xx, got %d", tm.DeliveryAttempts, calls500.Load())
	}
}

// A consumer that hangs must not delay the other consumer, and each queue
// keeps its order.
func TestDeliverySlowConsumerDoesNotBlockOthers(t *testing.T) {
	release := make(chan struct{})
	var slowEntered atomic.Int32
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slowEntered.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer slow.Close()
	defer close(release)

	rec := &webhookRecorder{}
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		w.WriteHeader(http.StatusOK)
	}))
	defer fast.Close()

	tm := fastTimings()
	tm.DeliveryTimeout = 10 * time.Second
	d := startDispatcher(t, map[string]string{ConsumerSage: slow.URL, ConsumerTTS: fast.URL}, tm)
	for i := 1; i <= 5; i++ {
		env := mustEnvelope(t, fmt.Sprintf("as:c:message:%d", i), "message", "c", `{}`)
		d.Enqueue(ConsumerSage, env)
		d.Enqueue(ConsumerTTS, env)
	}
	waitFor(t, "fast consumer got all five", func() bool { return len(rec.all()) == 5 })
	for i, r := range rec.all() {
		if want := fmt.Sprintf("as:c:message:%d", i+1); r.header.Get(HeaderEventID) != want {
			t.Errorf("order broken at %d: got %s", i, r.header.Get(HeaderEventID))
		}
	}
	if slowEntered.Load() != 1 {
		t.Errorf("slow consumer should have exactly one request in flight, got %d", slowEntered.Load())
	}
	for _, st := range d.Snapshot() {
		if st.Consumer == ConsumerSage && (st.Depth != 4 || !st.InFlight) {
			t.Errorf("unexpected slow queue status: %+v", st)
		}
	}
}

func TestDeliveryQueueDropsOldestWhenFull(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 10)
	rec := &webhookRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		entered <- struct{}{}
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	tm := fastTimings()
	tm.QueueSize = 2
	d := startDispatcher(t, map[string]string{ConsumerSage: srv.URL}, tm)
	d.Enqueue(ConsumerSage, mustEnvelope(t, "e1", "message", "c", `{}`))
	<-entered // e1 is in flight
	for _, id := range []string{"e2", "e3", "e4"} {
		d.Enqueue(ConsumerSage, mustEnvelope(t, id, "message", "c", `{}`))
	}
	st := d.Snapshot()[0]
	if st.Depth != 2 || st.Dropped != 1 {
		t.Fatalf("expected depth 2 and 1 dropped, got %+v", st)
	}
	close(release)
	waitFor(t, "remaining deliveries", func() bool { return len(rec.all()) == 3 })
	var ids []string
	for _, r := range rec.all() {
		ids = append(ids, r.header.Get(HeaderEventID))
	}
	if ids[0] != "e1" || ids[1] != "e3" || ids[2] != "e4" {
		t.Errorf("expected e1,e3,e4 (e2 dropped), got %v", ids)
	}
}

func TestDeliveryDoesNotFollowRedirects(t *testing.T) {
	var targetHit atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { targetHit.Store(true) }))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()

	d := startDispatcher(t, map[string]string{ConsumerSage: redirect.URL}, fastTimings())
	d.Enqueue(ConsumerSage, mustEnvelope(t, "x", "message", "c", `{}`))
	waitFor(t, "failed", func() bool { st := d.Snapshot(); return len(st) == 1 && st[0].Failed == 1 })
	if targetHit.Load() {
		t.Error("redirect was followed")
	}
}

package altstream

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type eventSink struct {
	mu     sync.Mutex
	events []rawEvent
}

func (s *eventSink) add(ev rawEvent) {
	s.mu.Lock()
	s.events = append(s.events, ev)
	s.mu.Unlock()
}

func (s *eventSink) ids() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.events))
	for i, ev := range s.events {
		out[i] = ev.Type + "/" + ev.EventID
	}
	return out
}

// The server drops the connection twice and replays an event each time it
// resumes. Framing and ids are as seen live: ": ping" keepalives, "id:" then
// "data:", no "event:" field, and random (not increasing) ids. The proxy must
// send Last-Event-ID and still deliver each event once.
func TestStreamReconnectResumesWithoutDuplicates(t *testing.T) {
	var conns atomic.Int32
	var mu sync.Mutex
	var lastIDs []string
	msg := func(id, typ string) string {
		return fmt.Sprintf("id: %s\ndata: {\"id\":\"%s\",\"type\":\"%s\",\"source\":\"local\",\"sourceChannel\":\"elouyn\",\"sentAt\":1793740948000}\n\n", id, id, typ)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/chat/stream" || r.URL.Query().Get("channel") != "elouyn" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		lastIDs = append(lastIDs, r.Header.Get("Last-Event-ID"))
		mu.Unlock()
		sseHeaders(w)
		sseWrite(w, ": ping\n\n")
		switch conns.Add(1) {
		case 1:
			sseWrite(w, "%s", msg("909017921", "message"))
			// Multi-line data for one event.
			sseWrite(w, "id: 347728344\ndata: {\"id\":\"347728344\",\n")
			sseWrite(w, "data: \"type\":\"message\"}\n\n")
			sseWrite(w, ": ping\n\n")
		case 2:
			sseWrite(w, "%s", msg("909017921", "message")) // replay, out of order
			sseWrite(w, "%s", msg("347728344", "message")) // replay
			sseWrite(w, "id: 5550001\ndata: {\"id\":\"5550001\",\"type\":\"shoutout\",\"source\":\"system\"}\n\n")
		case 3:
			sseWrite(w, "%s", msg("5550001", "shoutout")) // replay
			// Same id as message 347728344 but another type: not a duplicate.
			sseWrite(w, "data: {\"id\":\"347728344\",\"type\":\"delete\"}\n\n")
			// No type at all: still forwarded.
			sseWrite(w, "id: 42\ndata: {\"id\":\"42\"}\n\n")
			<-r.Context().Done()
		default:
			<-r.Context().Done()
		}
	}))
	defer srv.Close()

	sink := &eventSink{}
	m := newManager(newAPIClient(srv.URL, nil, nil), nil, nil,
		func(string) []credential { return []credential{{class: CredNone}} }, sink.add, fastTimings())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx)
	m.Sync([]string{"elouyn"})

	want := []string{"message/909017921", "message/347728344", "shoutout/5550001", "delete/347728344", "unknown/42"}
	waitFor(t, "five events", func() bool { return len(sink.ids()) >= len(want) })
	time.Sleep(20 * time.Millisecond) // let any wrong extra delivery show up
	got := sink.ids()
	if len(got) != len(want) {
		t.Fatalf("expected %v, got %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("expected %v, got %v", want, got)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(lastIDs) < 3 || lastIDs[0] != "" || lastIDs[1] != "347728344" || lastIDs[2] != "5550001" {
		t.Errorf("unexpected Last-Event-ID sequence: %q", lastIDs)
	}
	waitFor(t, "connected state", func() bool { return m.State("elouyn") == StateConnected })

	// Removing the last subscription stops the connection.
	m.Sync(nil)
	if len(m.Snapshot()) != 0 {
		t.Errorf("expected no connections after Sync(nil)")
	}
}

// Without SSE ids the proxy falls back to the JSON id for dedup and resume.
func TestStreamUsesJSONIDWithoutSSEID(t *testing.T) {
	var conns atomic.Int32
	var resume atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sseHeaders(w)
		if conns.Add(1) == 1 {
			sseWrite(w, "data: {\"id\":\"10492819\",\"type\":\"message\"}\n\n")
			return
		}
		resume.Store(r.Header.Get("Last-Event-ID"))
		sseWrite(w, "data: {\"id\":\"10492819\",\"type\":\"message\"}\n\n")
		<-r.Context().Done()
	}))
	defer srv.Close()

	sink := &eventSink{}
	m := newManager(newAPIClient(srv.URL, nil, nil), nil, nil,
		func(string) []credential { return nil }, sink.add, fastTimings())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx)
	m.Sync([]string{"c"})
	waitFor(t, "second connection", func() bool { return resume.Load() != nil })
	waitFor(t, "connected", func() bool { return m.State("c") == StateConnected })
	if got := sink.ids(); len(got) != 1 || got[0] != "message/10492819" {
		t.Errorf("expected one delivery, got %v", got)
	}
	if resume.Load() != "10492819" {
		t.Errorf("expected Last-Event-ID from JSON id, got %v", resume.Load())
	}
}

// Credential order: shared read token, then the channel's stored token, then none.
func TestStreamCredentialFallbackOrder(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	accept := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/chat/stream" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"channels":[],"pagination":{"hasMore":false}}`))
			return
		}
		auth := r.Header.Get("Authorization")
		mu.Lock()
		seen = append(seen, auth)
		ok := accept[auth]
		mu.Unlock()
		if !ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"Login required for channel"}`))
			return
		}
		sseHeaders(w)
		<-r.Context().Done()
	}))
	defer srv.Close()

	tm := fastTimings()
	newSvc := func(readToken string) *Service {
		cfg := Config{
			APIBase: srv.URL, AdminSecret: "admin", WebhookSecret: "hook", ReadToken: readToken,
			Callbacks: map[string]string{ConsumerSage: "http://127.0.0.1:1/cb", ConsumerTTS: "http://127.0.0.1:1/cb"},
			StorePath: filepath.Join(t.TempDir(), "subs.json"),
		}
		svc, err := NewService(cfg, Options{Timings: &tm})
		if err != nil {
			t.Fatal(err)
		}
		return svc
	}
	reset := func(accepted ...string) {
		mu.Lock()
		seen = nil
		accept = map[string]bool{}
		for _, a := range accepted {
			accept[a] = true
		}
		mu.Unlock()
	}
	seenCopy := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}

	t.Run("SharedRejectedFallsBackToChannelToken", func(t *testing.T) {
		reset("Bearer as_bot_chan")
		svc := newSvc("as_bot_shared")
		_, _, _, _ = svc.store.Put(ConsumerTTS, "adult", "as_bot_chan")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		svc.Start(ctx)
		waitFor(t, "connected", func() bool { return svc.manager.State("adult") == StateConnected })
		got := seenCopy()
		if len(got) != 2 || got[0] != "Bearer as_bot_shared" || got[1] != "Bearer as_bot_chan" {
			t.Errorf("unexpected credential order: %q", got)
		}
		if st := svc.manager.Snapshot(); len(st) != 1 || st[0].Credential != CredChannel {
			t.Errorf("expected credential class channel, got %+v", st)
		}
	})

	t.Run("SharedAcceptedIsUsedFirst", func(t *testing.T) {
		reset("Bearer as_bot_shared")
		svc := newSvc("as_bot_shared")
		_, _, _, _ = svc.store.Put(ConsumerSage, "c", "as_bot_chan")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		svc.Start(ctx)
		waitFor(t, "connected", func() bool { return svc.manager.State("c") == StateConnected })
		if got := seenCopy(); len(got) != 1 || got[0] != "Bearer as_bot_shared" {
			t.Errorf("unexpected credentials: %q", got)
		}
		if st := svc.manager.Snapshot(); st[0].Credential != CredShared {
			t.Errorf("expected shared credential, got %+v", st)
		}
	})

	t.Run("NoTokensConnectsUnauthenticated", func(t *testing.T) {
		reset("")
		svc := newSvc("")
		_, _, _, _ = svc.store.Put(ConsumerSage, "public", "")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		svc.Start(ctx)
		waitFor(t, "connected", func() bool { return svc.manager.State("public") == StateConnected })
		if got := seenCopy(); len(got) != 1 || got[0] != "" {
			t.Errorf("expected one unauthenticated request, got %q", got)
		}
		if st := svc.manager.Snapshot(); st[0].Credential != CredNone {
			t.Errorf("expected credential none, got %+v", st)
		}
	})

	t.Run("AllRejectedIsAuthError", func(t *testing.T) {
		reset()
		svc := newSvc("as_bot_shared")
		_, _, _, _ = svc.store.Put(ConsumerSage, "adult", "as_bot_chan")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		svc.Start(ctx)
		waitFor(t, "auth error class", func() bool {
			st := svc.manager.Snapshot()
			return len(st) == 1 && st[0].LastErrorClass == "auth" && len(seenCopy()) >= 3
		})
		got := seenCopy()
		if got[0] != "Bearer as_bot_shared" || got[1] != "Bearer as_bot_chan" || got[2] != "" {
			t.Errorf("unexpected credential order: %q", got)
		}
		waitFor(t, "auth_error state", func() bool {
			st := svc.manager.Snapshot()
			return st[0].State == StateAuthError || st[0].State == StateWaiting || st[0].State == StateConnecting
		})
	})
}

func TestClassifyStreamError(t *testing.T) {
	cases := map[int]string{401: "auth", 403: "auth", 404: "not_found", 429: "rate_limited", 503: "server_error", 400: "http_error"}
	for status, want := range cases {
		if got := classifyStreamError(&statusError{Status: status}); got != want {
			t.Errorf("status %d: got %q want %q", status, got, want)
		}
	}
	if classifyStreamError(errStalled) != "stalled" || classifyStreamError(errStreamEnded) != "stream_ended" {
		t.Error("sentinel errors misclassified")
	}
}

func TestBackoffDelayCapped(t *testing.T) {
	for attempt := 1; attempt < 40; attempt++ {
		d := backoffDelay(fastTimings().BackoffMin, fastTimings().BackoffMax, attempt)
		if d < 0 || d > fastTimings().BackoffMax {
			t.Fatalf("attempt %d: delay %v out of range", attempt, d)
		}
	}
}

// A stream that goes silent after its first keepalive is reconnected.
func TestStreamStallReconnects(t *testing.T) {
	var conns atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conns.Add(1)
		sseHeaders(w)
		sseWrite(w, ": ping\n\n")
		<-r.Context().Done()
	}))
	defer srv.Close()

	tm := fastTimings()
	tm.StallTimeout = 30 * time.Millisecond
	m := newManager(newAPIClient(srv.URL, nil, nil), nil, nil,
		func(string) []credential { return nil }, func(rawEvent) {}, tm)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx)
	m.Sync([]string{"quiet"})
	waitFor(t, "reconnect after stall", func() bool { return conns.Load() >= 2 })
	waitFor(t, "stalled error class", func() bool {
		st := m.Snapshot()
		return len(st) == 1 && st[0].LastErrorClass == "stalled"
	})
}

// A connect that hangs (no headers, or headers but no first byte) times out
// and moves on to the next credential, as seen live with a shared token on
// another channel's 18+ stream.
func TestStreamConnectTimeoutFallsBackToNextCredential(t *testing.T) {
	for _, mode := range []string{"no-headers", "no-first-byte"} {
		t.Run(mode, func(t *testing.T) {
			var mu sync.Mutex
			var seen []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth := r.Header.Get("Authorization")
				mu.Lock()
				seen = append(seen, auth)
				mu.Unlock()
				if auth == "Bearer shared" {
					if mode == "no-first-byte" {
						w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
						w.WriteHeader(http.StatusOK)
						w.(http.Flusher).Flush()
					}
					<-r.Context().Done()
					return
				}
				sseHeaders(w)
				sseWrite(w, ": ping\n\n")
				<-r.Context().Done()
			}))
			defer srv.Close()

			tm := fastTimings()
			tm.ConnectTimeout = 40 * time.Millisecond
			m := newManager(newAPIClient(srv.URL, nil, nil), nil, nil, func(string) []credential {
				return []credential{{class: CredShared, token: "shared"}, {class: CredChannel, token: "chan"}, {class: CredNone}}
			}, func(rawEvent) {}, tm)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			m.Start(ctx)
			m.Sync([]string{"adult"})

			waitFor(t, "connected with channel token", func() bool {
				st := m.Snapshot()
				return len(st) == 1 && st[0].State == StateConnected && st[0].Credential == CredChannel
			})
			if st := m.Snapshot()[0]; st.LastErrorClass != "connect_timeout" {
				t.Errorf("expected connect_timeout error class, got %+v", st)
			}
			// The healthy connection must outlive ConnectTimeout (pings reset it).
			time.Sleep(3 * tm.ConnectTimeout)
			mu.Lock()
			defer mu.Unlock()
			if len(seen) != 2 || seen[0] != "Bearer shared" || seen[1] != "Bearer chan" {
				t.Errorf("unexpected credential order: %q", seen)
			}
		})
	}
}

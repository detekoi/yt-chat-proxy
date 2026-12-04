package altstream

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Credential classes, reported in /health. The token itself is never exposed.
const (
	CredShared  = "shared"  // ALTSTREAM_READ_TOKEN
	CredChannel = "channel" // a token stored with a subscription
	CredNone    = "none"    // unauthenticated (works for non-18+ channels)
)

type credential struct {
	class string
	token string
}

// Connection states.
const (
	StateWaiting    = "waiting" // queued on the connect limiter
	StateConnecting = "connecting"
	StateConnected  = "connected"
	StateRetrying   = "retrying"   // backing off after an error
	StateAuthError  = "auth_error" // every credential got 401/403/404; slow retry
)

// rawEvent is one chat event read from a stream.
type rawEvent struct {
	Channel string
	Type    string
	EventID string // SSE id, else JSON id, else a content hash
	Data    json.RawMessage
}

// ConnStatus is the /health view of one channel connection.
type ConnStatus struct {
	Channel        string     `json:"channel"`
	State          string     `json:"state"`
	Credential     string     `json:"credential"`
	ConnectedAt    *time.Time `json:"connectedAt,omitempty"`
	LastEventAt    *time.Time `json:"lastEventAt,omitempty"`
	LastErrorClass string     `json:"lastErrorClass,omitempty"`
	LastErrorAt    *time.Time `json:"lastErrorAt,omitempty"`
	NextRetryAt    *time.Time `json:"nextRetryAt,omitempty"`
	Connects       int        `json:"connects"`
	Events         uint64     `json:"events"`
}

var (
	errStalled        = errors.New("altstream: stream stalled")
	errStreamEnded    = errors.New("altstream: stream ended")
	errConnectTimeout = errors.New("altstream: no response or first byte in time")
)

// TypeUnknown is used for an event that has no JSON type and no SSE event name.
const TypeUnknown = "unknown"

// Manager keeps one SSE connection per subscribed channel.
type Manager struct {
	api            *apiClient
	connectLimiter *Limiter
	requestLimiter *Limiter
	credentials    func(channel string) []credential
	onEvent        func(rawEvent)
	t              Timings

	mu    sync.Mutex
	ctx   context.Context
	conns map[string]*streamConn
}

type streamConn struct {
	channel string
	cancel  context.CancelFunc
	wake    chan struct{}
	recent  *recentIDs

	mu          sync.Mutex
	status      ConnStatus
	lastEventID string
}

func newManager(api *apiClient, connectLimiter, requestLimiter *Limiter, creds func(string) []credential, onEvent func(rawEvent), t Timings) *Manager {
	return &Manager{
		api:            api,
		connectLimiter: connectLimiter,
		requestLimiter: requestLimiter,
		credentials:    creds,
		onEvent:        onEvent,
		t:              t,
		conns:          map[string]*streamConn{},
	}
}

// Start sets the parent context for connections started by Sync.
func (m *Manager) Start(ctx context.Context) {
	m.mu.Lock()
	m.ctx = ctx
	m.mu.Unlock()
}

// Sync starts connections for channels not yet connected and stops those no
// longer in the list.
func (m *Manager) Sync(channels []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx == nil {
		return
	}
	want := map[string]bool{}
	for _, ch := range channels {
		want[ch] = true
		if _, ok := m.conns[ch]; ok {
			continue
		}
		ctx, cancel := context.WithCancel(m.ctx)
		c := &streamConn{
			channel: ch,
			cancel:  cancel,
			wake:    make(chan struct{}, 1),
			recent:  newRecentIDs(m.t.RecentIDs),
			status:  ConnStatus{Channel: ch, State: StateWaiting},
		}
		m.conns[ch] = c
		slog.Info("altstream: starting channel connection", "channel", ch)
		go m.run(ctx, c)
	}
	for ch, c := range m.conns {
		if !want[ch] {
			slog.Info("altstream: stopping channel connection", "channel", ch)
			c.cancel()
			delete(m.conns, ch)
		}
	}
}

// Wake cuts short a channel's backoff wait and restarts its credential
// order, e.g. after a new token was stored.
func (m *Manager) Wake(channel string) {
	m.mu.Lock()
	c := m.conns[channel]
	m.mu.Unlock()
	if c == nil {
		return
	}
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// Snapshot returns the status of every connection, sorted by channel.
func (m *Manager) Snapshot() []ConnStatus {
	m.mu.Lock()
	conns := make([]*streamConn, 0, len(m.conns))
	for _, c := range m.conns {
		conns = append(conns, c)
	}
	m.mu.Unlock()
	out := make([]ConnStatus, 0, len(conns))
	for _, c := range conns {
		c.mu.Lock()
		out = append(out, c.status)
		c.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Channel < out[j].Channel })
	return out
}

// State returns one channel's connection state ("" if none).
func (m *Manager) State(channel string) string {
	m.mu.Lock()
	c := m.conns[channel]
	m.mu.Unlock()
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status.State
}

func (c *streamConn) update(fn func(st *ConnStatus)) {
	c.mu.Lock()
	fn(&c.status)
	c.mu.Unlock()
}

func (c *streamConn) getLastEventID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastEventID
}

func (m *Manager) run(ctx context.Context, c *streamConn) {
	attempt := 0
	credIdx := 0
	for {
		c.update(func(st *ConnStatus) { st.State = StateWaiting; st.NextRetryAt = nil })
		if m.connectLimiter.Wait(ctx) != nil || m.requestLimiter.Wait(ctx) != nil {
			return
		}
		creds := m.credentials(c.channel)
		if len(creds) == 0 {
			creds = []credential{{class: CredNone}}
		}
		if credIdx >= len(creds) {
			credIdx = 0
		}
		cred := creds[credIdx]
		c.update(func(st *ConnStatus) {
			st.State = StateConnecting
			st.Credential = cred.class
			st.Connects++
		})

		start := time.Now()
		connected, err := m.runOnce(ctx, c, cred)
		if ctx.Err() != nil {
			return
		}
		class := classifyStreamError(err)
		if connected && time.Since(start) >= m.t.StableAfter {
			attempt = 0
		}
		attempt++

		var delay time.Duration
		state := StateRetrying
		switch class {
		case "auth", "not_found":
			credIdx++
			if credIdx < len(creds) {
				// Try the next credential soon; the slow class applies only once
				// every credential has failed.
				delay = jitter(m.t.BackoffMin)
				slog.Warn("altstream: stream rejected credential, trying next", "channel", c.channel, "credential", cred.class, "errorClass", class)
			} else {
				credIdx = 0
				state = StateAuthError
				delay = backoffDelay(m.t.AuthBackoffMin, m.t.AuthBackoffMax, attempt)
				slog.Warn("altstream: stream rejected every credential", "channel", c.channel, "errorClass", class, "err", err, "retryIn", delay.String())
			}
		case "connect_timeout":
			// A shared token can make AltStream hang instead of answering 401 on
			// another channel's 18+ stream, so a hang also moves to the next
			// credential. At the end of the list it wraps with normal backoff.
			credIdx++
			if credIdx < len(creds) {
				delay = jitter(m.t.BackoffMin)
			} else {
				credIdx = 0
				delay = backoffDelay(m.t.BackoffMin, m.t.BackoffMax, attempt)
			}
			slog.Warn("altstream: stream connect timed out", "channel", c.channel, "credential", cred.class, "retryIn", delay.String())
		case "rate_limited":
			delay = backoffDelay(m.t.RateLimitBackoff, m.t.BackoffMax*2, attempt)
			var se *statusError
			if errors.As(err, &se) && se.RetryAfter > delay {
				delay = se.RetryAfter
			}
			slog.Warn("altstream: stream rate limited", "channel", c.channel, "retryIn", delay.String())
		default:
			delay = backoffDelay(m.t.BackoffMin, m.t.BackoffMax, attempt)
			slog.Warn("altstream: stream disconnected", "channel", c.channel, "errorClass", class, "err", err, "retryIn", delay.String())
		}

		now := time.Now()
		next := now.Add(delay)
		c.update(func(st *ConnStatus) {
			st.State = state
			st.ConnectedAt = nil
			st.LastErrorClass = class
			st.LastErrorAt = &now
			st.NextRetryAt = &next
		})

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-c.wake:
			timer.Stop()
			attempt = 0
			credIdx = 0
		}
	}
}

// runOnce holds one connection until it fails. connected reports whether the
// server accepted it (HTTP 200).
func (m *Manager) runOnce(ctx context.Context, c *streamConn, cred credential) (connected bool, err error) {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// One watchdog covers the whole connection. Until the first line arrives
	// it allows ConnectTimeout (response headers plus the first ": ping");
	// after that, every line resets it to StallTimeout.
	var fired, gotLine atomic.Bool
	watchdog := time.AfterFunc(m.t.ConnectTimeout, func() {
		fired.Store(true)
		cancel()
	})
	defer watchdog.Stop()

	resp, err := m.api.openStream(sctx, c.channel, cred.token, c.getLastEventID())
	if err != nil {
		if fired.Load() {
			return false, errConnectTimeout
		}
		return false, err
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "" && !strings.HasPrefix(ct, "text/event-stream") {
		slog.Warn("altstream: unexpected stream content type", "channel", c.channel, "contentType", ct)
	}

	now := time.Now()
	c.update(func(st *ConnStatus) {
		st.State = StateConnected
		st.ConnectedAt = &now
		st.NextRetryAt = nil
	})
	slog.Info("altstream: stream connected", "channel", c.channel, "credential", cred.class, "resume", c.getLastEventID() != "")

	r := newSSEReader(resp.Body)
	r.lastEventID = c.getLastEventID()
	r.onLine = func() {
		gotLine.Store(true)
		watchdog.Reset(m.t.StallTimeout)
	}
	for {
		ev, err := r.Next()
		if err != nil {
			switch {
			case fired.Load() && !gotLine.Load():
				return true, errConnectTimeout
			case fired.Load():
				return true, errStalled
			case errors.Is(err, io.EOF):
				return true, errStreamEnded
			}
			return true, err
		}
		m.handleSSE(c, ev, r.lastEventID)
	}
}

func (m *Manager) handleSSE(c *streamConn, ev sseEvent, streamLastID string) {
	objs := splitEventData(ev.Data)
	if len(objs) == 0 {
		slog.Debug("altstream: ignoring non-JSON SSE data", "channel", c.channel, "event", ev.Event)
		return
	}
	for _, raw := range objs {
		var head struct {
			ID   flexString `json:"id"`
			Type flexString `json:"type"`
		}
		_ = json.Unmarshal(raw, &head)
		typ := string(head.Type)
		if typ == "" {
			typ = ev.Event
		}
		if typ == "" {
			// Never drop an event: AltStream has undocumented types.
			typ = TypeUnknown
		}
		id := string(head.ID)
		if ev.HasID && ev.ID != "" && len(objs) == 1 {
			id = ev.ID
		}
		if id == "" {
			sum := sha256.Sum256(raw)
			id = "h" + hex.EncodeToString(sum[:12])
		}

		// Resume point: the SSE id buffer if the server sends ids, else the JSON
		// id. AltStream ids are random, not increasing, so the resume is a hint
		// only; duplicates are caught by the recent-id set below.
		resume := streamLastID
		if resume == "" {
			resume = string(head.ID)
		}
		c.mu.Lock()
		if resume != "" {
			c.lastEventID = resume
		}
		c.mu.Unlock()

		// Key on type too: a delete may reuse the id of the message it removes.
		if !c.recent.add(typ + "\x00" + id) {
			slog.Debug("altstream: dropping replayed event", "channel", c.channel, "type", typ, "eventId", id)
			continue
		}
		now := time.Now()
		c.update(func(st *ConnStatus) {
			st.LastEventAt = &now
			st.Events++
		})
		m.onEvent(rawEvent{Channel: c.channel, Type: typ, EventID: id, Data: raw})
	}
}

// splitEventData returns the JSON objects in an SSE data field: one object,
// or each object of a JSON array. Anything else yields nil.
func splitEventData(data string) []json.RawMessage {
	d := strings.TrimSpace(data)
	if d == "" {
		return nil
	}
	switch d[0] {
	case '{':
		if json.Valid([]byte(d)) {
			return []json.RawMessage{json.RawMessage(d)}
		}
	case '[':
		var arr []json.RawMessage
		if json.Unmarshal([]byte(d), &arr) != nil {
			return nil
		}
		out := arr[:0]
		for _, el := range arr {
			if t := strings.TrimSpace(string(el)); strings.HasPrefix(t, "{") {
				out = append(out, json.RawMessage(t))
			}
		}
		return out
	}
	return nil
}

func classifyStreamError(err error) string {
	var se *statusError
	switch {
	case err == nil:
		return "stream_ended"
	case errors.As(err, &se):
		switch {
		case se.Status == http.StatusUnauthorized || se.Status == http.StatusForbidden:
			return "auth"
		case se.Status == http.StatusNotFound:
			return "not_found"
		case se.Status == http.StatusTooManyRequests:
			return "rate_limited"
		case se.Status >= 500:
			return "server_error"
		default:
			return "http_error"
		}
	case errors.Is(err, errConnectTimeout):
		return "connect_timeout"
	case errors.Is(err, errStalled):
		return "stalled"
	case errors.Is(err, errStreamEnded):
		return "stream_ended"
	case errors.Is(err, bufio.ErrTooLong):
		return "protocol"
	default:
		return "network"
	}
}

// backoffDelay is exponential (min * 2^(attempt-1), capped at max) with
// "equal jitter": a random value in [d/2, d].
func backoffDelay(min, max time.Duration, attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := min
	for i := 1; i < attempt && d < max; i++ {
		d *= 2
	}
	if d > max || d <= 0 {
		d = max
	}
	return jitter(d)
}

func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	half := d / 2
	return half + time.Duration(rand.Int64N(int64(d-half)+1))
}

// recentIDs is a fixed-size set of recently seen ids (FIFO eviction).
type recentIDs struct {
	mu   sync.Mutex
	ring []string
	pos  int
	set  map[string]struct{}
}

func newRecentIDs(n int) *recentIDs {
	if n < 1 {
		n = 1
	}
	return &recentIDs{ring: make([]string, n), set: make(map[string]struct{}, n)}
}

// add records id and reports whether it was new.
func (r *recentIDs) add(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.set[id]; ok {
		return false
	}
	if old := r.ring[r.pos]; old != "" {
		delete(r.set, old)
	}
	r.ring[r.pos] = id
	r.set[id] = struct{}{}
	r.pos = (r.pos + 1) % len(r.ring)
	return true
}

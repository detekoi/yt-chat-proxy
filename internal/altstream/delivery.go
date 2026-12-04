package altstream

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"time"
)

// Webhook headers.
const (
	HeaderEventID   = "X-Wildcat-Event-Id"
	HeaderTimestamp = "X-Wildcat-Timestamp"
	HeaderSignature = "X-Wildcat-Signature"
)

// Envelope is one webhook body, built once per event and shared by consumers.
type Envelope struct {
	ID      string
	Type    string
	Channel string
	Body    []byte
}

type envelopeJSON struct {
	ID       string          `json:"id"`
	Platform string          `json:"platform"`
	Type     string          `json:"type"`
	Channel  envelopeChannel `json:"channel"`
	Event    json.RawMessage `json:"event"`
	SentAt   string          `json:"sentAt"`
}

type envelopeChannel struct {
	Login string `json:"login"`
}

// buildEnvelope wraps the raw event. The event JSON is embedded as is (only
// insignificant whitespace may be compacted; HTML characters are not escaped).
func buildEnvelope(id, typ, channel string, event json.RawMessage, sentAt time.Time) (Envelope, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	err := enc.Encode(envelopeJSON{
		ID:       id,
		Platform: "altstream",
		Type:     typ,
		Channel:  envelopeChannel{Login: channel},
		Event:    event,
		SentAt:   sentAt.UTC().Format(time.RFC3339),
	})
	if err != nil {
		return Envelope{}, err
	}
	return Envelope{ID: id, Type: typ, Channel: channel, Body: bytes.TrimRight(buf.Bytes(), "\n")}, nil
}

// Sign returns the X-Wildcat-Signature value:
// "sha256=" + hex(HMAC-SHA256(secret, id + timestamp + body)).
func Sign(secret []byte, id, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(id))
	mac.Write([]byte(timestamp))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// QueueStatus is the /health view of one (consumer, channel) delivery queue.
type QueueStatus struct {
	Consumer        string     `json:"consumer"`
	Channel         string     `json:"channel"`
	Depth           int        `json:"depth"`
	InFlight        bool       `json:"inFlight"`
	Delivered       uint64     `json:"delivered"`
	Failed          uint64     `json:"failed"`
	Dropped         uint64     `json:"dropped"`
	LastStatus      int        `json:"lastStatus,omitempty"`
	LastErrorClass  string     `json:"lastErrorClass,omitempty"`
	LastErrorAt     *time.Time `json:"lastErrorAt,omitempty"`
	LastDeliveredAt *time.Time `json:"lastDeliveredAt,omitempty"`
}

// Dispatcher delivers envelopes with one ordered queue and one worker per
// (consumer, channel), so a slow consumer never blocks another consumer or
// another channel.
type Dispatcher struct {
	secret    []byte
	callbacks map[string]string
	client    *http.Client
	t         Timings

	mu     sync.Mutex
	ctx    context.Context
	queues map[subKey]*deliveryQueue
	warned map[string]bool
}

type deliveryQueue struct {
	consumer string
	channel  string
	url      string
	signal   chan struct{}
	cancel   context.CancelFunc

	mu     sync.Mutex
	items  []Envelope
	status QueueStatus
}

func newDispatcher(secret string, callbacks map[string]string, client *http.Client, t Timings) *Dispatcher {
	if client == nil {
		client = &http.Client{}
	}
	// Never follow redirects: a 30x would turn the POST into a GET, and the
	// target host must stay the configured one.
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	cb := map[string]string{}
	for k, v := range callbacks {
		cb[k] = v
	}
	return &Dispatcher{
		secret:    []byte(secret),
		callbacks: cb,
		client:    &c,
		t:         t,
		queues:    map[subKey]*deliveryQueue{},
		warned:    map[string]bool{},
	}
}

func (d *Dispatcher) Start(ctx context.Context) {
	d.mu.Lock()
	d.ctx = ctx
	d.mu.Unlock()
}

// HasCallback reports whether a consumer has a configured callback URL.
func (d *Dispatcher) HasCallback(consumer string) bool {
	return d.callbacks[consumer] != ""
}

// Enqueue adds env to the consumer's queue for env.Channel. When the queue is
// full the oldest envelope is dropped.
func (d *Dispatcher) Enqueue(consumer string, env Envelope) {
	d.mu.Lock()
	if d.ctx == nil {
		d.mu.Unlock()
		return
	}
	url := d.callbacks[consumer]
	if url == "" {
		if !d.warned[consumer] {
			d.warned[consumer] = true
			slog.Warn("altstream: no callback configured, events for this consumer are dropped", "consumer", consumer)
		}
		d.mu.Unlock()
		return
	}
	k := subKey{consumer, env.Channel}
	q := d.queues[k]
	if q == nil {
		ctx, cancel := context.WithCancel(d.ctx)
		q = &deliveryQueue{
			consumer: consumer,
			channel:  env.Channel,
			url:      url,
			signal:   make(chan struct{}, 1),
			cancel:   cancel,
			status:   QueueStatus{Consumer: consumer, Channel: env.Channel},
		}
		d.queues[k] = q
		go d.worker(ctx, q)
	}
	d.mu.Unlock()

	q.mu.Lock()
	if len(q.items) >= d.t.QueueSize {
		dropped := q.items[0]
		copy(q.items, q.items[1:])
		q.items = q.items[:len(q.items)-1]
		q.status.Dropped++
		slog.Warn("altstream: delivery queue full, dropped oldest event",
			"consumer", consumer, "channel", env.Channel, "droppedId", dropped.ID, "droppedType", dropped.Type)
	}
	q.items = append(q.items, env)
	q.mu.Unlock()
	select {
	case q.signal <- struct{}{}:
	default:
	}
}

// Remove stops and discards the queue for (consumer, channel).
func (d *Dispatcher) Remove(consumer, channel string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	k := subKey{consumer, channel}
	if q := d.queues[k]; q != nil {
		q.cancel()
		delete(d.queues, k)
	}
}

// Snapshot returns every queue's status, sorted by channel then consumer.
func (d *Dispatcher) Snapshot() []QueueStatus {
	d.mu.Lock()
	qs := make([]*deliveryQueue, 0, len(d.queues))
	for _, q := range d.queues {
		qs = append(qs, q)
	}
	d.mu.Unlock()
	out := make([]QueueStatus, 0, len(qs))
	for _, q := range qs {
		q.mu.Lock()
		st := q.status
		st.Depth = len(q.items)
		q.mu.Unlock()
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Channel != out[j].Channel {
			return out[i].Channel < out[j].Channel
		}
		return out[i].Consumer < out[j].Consumer
	})
	return out
}

func (d *Dispatcher) worker(ctx context.Context, q *deliveryQueue) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-q.signal:
		}
		for {
			q.mu.Lock()
			if len(q.items) == 0 {
				q.mu.Unlock()
				break
			}
			env := q.items[0]
			q.items = q.items[1:]
			q.status.InFlight = true
			q.mu.Unlock()

			d.deliver(ctx, q, env)

			q.mu.Lock()
			q.status.InFlight = false
			q.mu.Unlock()
			if ctx.Err() != nil {
				return
			}
		}
	}
}

func (d *Dispatcher) deliver(ctx context.Context, q *deliveryQueue, env Envelope) {
	attempts := d.t.DeliveryAttempts
	if attempts < 1 {
		attempts = 1
	}
	for attempt := 1; attempt <= attempts; attempt++ {
		status, retryAfter, err := d.post(ctx, q.url, env)
		now := time.Now()
		if err == nil && status >= 200 && status < 300 {
			q.mu.Lock()
			q.status.Delivered++
			q.status.LastStatus = status
			q.status.LastDeliveredAt = &now
			q.mu.Unlock()
			return
		}
		if ctx.Err() != nil {
			return
		}
		class, retryable := classifyDelivery(status, err)
		q.mu.Lock()
		q.status.LastStatus = status
		q.status.LastErrorClass = class
		q.status.LastErrorAt = &now
		q.mu.Unlock()

		if !retryable || attempt == attempts {
			q.mu.Lock()
			q.status.Failed++
			q.mu.Unlock()
			slog.Error("altstream: webhook delivery failed",
				"consumer", q.consumer, "channel", q.channel, "id", env.ID, "type", env.Type,
				"status", status, "errorClass", class, "err", err, "attempts", attempt)
			return
		}
		delay := backoffDelay(d.t.DeliveryBackoffMin, d.t.DeliveryBackoffMax, attempt)
		if retryAfter > delay {
			delay = min(retryAfter, d.t.DeliveryBackoffMax)
		}
		slog.Warn("altstream: webhook delivery retry",
			"consumer", q.consumer, "channel", q.channel, "id", env.ID,
			"status", status, "errorClass", class, "err", err, "attempt", attempt, "retryIn", delay.String())
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func (d *Dispatcher) post(ctx context.Context, url string, env Envelope) (int, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, d.t.DeliveryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(env.Body))
	if err != nil {
		return 0, 0, err
	}
	ts := time.Now().UTC().Format(time.RFC3339)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set(HeaderEventID, env.ID)
	req.Header.Set(HeaderTimestamp, ts)
	req.Header.Set(HeaderSignature, Sign(d.secret, env.ID, ts, env.Body))
	resp, err := d.client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	resp.Body.Close()
	return resp.StatusCode, parseRetryAfter(resp.Header.Get("Retry-After")), nil
}

// classifyDelivery maps a result to an error class and whether to retry:
// network errors, 5xx, and 429 retry; any other status does not.
func classifyDelivery(status int, err error) (string, bool) {
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "timeout", true
		}
		return "network", true
	}
	switch {
	case status == http.StatusTooManyRequests:
		return "rate_limited", true
	case status >= 500:
		return "server_error", true
	case status >= 400:
		return "rejected", false
	default:
		return "unexpected_status", false
	}
}

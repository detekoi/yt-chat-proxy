// Package altstream holds AltStream chat connections on behalf of bots that
// scale to zero, and pushes each event to them as a signed HTTP webhook.
//
// The flow is: a bot registers a subscription (consumer + channel + bot token)
// through the admin API; the Manager keeps one SSE connection per subscribed
// channel; the Directory polls the public sidebar for live state; every event
// is wrapped in an envelope and queued per (consumer, channel) by the
// Dispatcher, which signs and POSTs it to the consumer's callback URL.
package altstream

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	ConsumerSage = "sage"
	ConsumerTTS  = "tts"

	DefaultAPIBase   = "https://altstream.online"
	DefaultStorePath = "/data/altstream-subscriptions.json"
)

// consumers is the fixed set of webhook consumers, in token-preference order.
var consumers = []string{ConsumerSage, ConsumerTTS}

func validConsumer(c string) bool {
	return c == ConsumerSage || c == ConsumerTTS
}

// Config is the AltStream ingest configuration, read from the environment.
type Config struct {
	APIBase       string
	AdminSecret   string
	WebhookSecret string
	// ReadToken, when set, is the Bearer token for every SSE connection
	// (AltStream accepts any valid bot token for reading a chat stream).
	// Stored per-channel tokens are the fallback on 401/403.
	ReadToken string
	// Callbacks maps a consumer to its webhook URL. Callback URLs only ever come
	// from here, never from a request, so the admin API cannot be used to make
	// the proxy call arbitrary hosts.
	Callbacks map[string]string
	StorePath string
}

// ConfigFromEnv reads the configuration. getenv is usually os.Getenv.
func ConfigFromEnv(getenv func(string) string) Config {
	if getenv == nil {
		getenv = os.Getenv
	}
	get := func(k string) string { return strings.TrimSpace(getenv(k)) }
	cfg := Config{
		APIBase:       strings.TrimRight(get("ALTSTREAM_API_BASE"), "/"),
		AdminSecret:   get("ALTSTREAM_ADMIN_SECRET"),
		WebhookSecret: get("ALTSTREAM_WEBHOOK_SECRET"),
		ReadToken:     get("ALTSTREAM_READ_TOKEN"),
		Callbacks: map[string]string{
			ConsumerSage: get("ALTSTREAM_CALLBACK_SAGE"),
			ConsumerTTS:  get("ALTSTREAM_CALLBACK_TTS"),
		},
		StorePath: get("ALTSTREAM_STORE_PATH"),
	}
	if cfg.APIBase == "" {
		cfg.APIBase = DefaultAPIBase
	}
	if cfg.StorePath == "" {
		cfg.StorePath = DefaultStorePath
	}
	return cfg
}

// Enabled reports whether the feature should run. Both secrets are required.
func (c Config) Enabled() bool {
	return c.AdminSecret != "" && c.WebhookSecret != ""
}

// Validate checks the URLs. An empty callback is allowed (that consumer is
// simply not configured); a malformed one is an error.
func (c Config) Validate() error {
	if err := checkHTTPURL(c.APIBase); err != nil {
		return fmt.Errorf("ALTSTREAM_API_BASE: %w", err)
	}
	for _, consumer := range consumers {
		u := c.Callbacks[consumer]
		if u == "" {
			continue
		}
		if err := checkHTTPURL(u); err != nil {
			return fmt.Errorf("ALTSTREAM_CALLBACK_%s: %w", strings.ToUpper(consumer), err)
		}
	}
	return nil
}

func checkHTTPURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("must be an absolute http(s) URL")
	}
	return nil
}

// Timings holds every delay and limit, so tests can run with tiny values.
type Timings struct {
	// ConnectInterval/ConnectBurst limit new SSE connects (default: one per 2s,
	// i.e. at most 30 per minute).
	ConnectInterval time.Duration
	ConnectBurst    int
	// RequestInterval/RequestBurst is the shared limiter for every request to
	// AltStream (connects and sidebar pages). AltStream allows 60/min per IP.
	RequestInterval time.Duration
	RequestBurst    int

	BackoffMin time.Duration // network / 5xx / stream end
	BackoffMax time.Duration
	// Slower retry class for 401/403/404: a bad token or channel will not fix
	// itself quickly, and hammering it wastes the shared rate limit.
	AuthBackoffMin time.Duration
	AuthBackoffMax time.Duration
	// RateLimitBackoff is the minimum wait after a 429 (Retry-After wins if larger).
	RateLimitBackoff time.Duration
	// StableAfter is how long a connection must stay up before the backoff
	// attempt counter resets.
	StableAfter time.Duration
	// ConnectTimeout bounds the time from request start to the first line of
	// the stream (AltStream sends ": ping" at connect).
	ConnectTimeout time.Duration
	// StallTimeout reconnects a stream that has sent no line at all (AltStream
	// sends a ": ping" comment every 15s) for this long.
	StallTimeout time.Duration

	DirectoryInterval time.Duration
	DirectoryMinGap   time.Duration // minimum gap between polls when kicked
	DirectoryMaxPages int
	OfflineAfter      int // consecutive "not live" polls before stream.offline

	DeliveryTimeout    time.Duration
	DeliveryAttempts   int
	DeliveryBackoffMin time.Duration
	DeliveryBackoffMax time.Duration
	QueueSize          int

	RecentIDs int // per-channel dedup window
}

// DefaultTimings are the production values.
func DefaultTimings() Timings {
	return Timings{
		ConnectInterval: 2 * time.Second,
		ConnectBurst:    1,
		// 50/min sustained with a burst of 5 keeps us under 60/min in any window.
		RequestInterval: 1200 * time.Millisecond,
		RequestBurst:    5,

		BackoffMin:       time.Second,
		BackoffMax:       60 * time.Second,
		AuthBackoffMin:   time.Minute,
		AuthBackoffMax:   15 * time.Minute,
		RateLimitBackoff: 30 * time.Second,
		StableAfter:      30 * time.Second,
		ConnectTimeout:   20 * time.Second,
		StallTimeout:     45 * time.Second,

		DirectoryInterval: 60 * time.Second,
		DirectoryMinGap:   10 * time.Second,
		DirectoryMaxPages: 20,
		OfflineAfter:      2,

		// Cloud Run cold starts can take several seconds, so the first attempt
		// already gets the full timeout.
		DeliveryTimeout:    10 * time.Second,
		DeliveryAttempts:   5,
		DeliveryBackoffMin: time.Second,
		DeliveryBackoffMax: 30 * time.Second,
		QueueSize:          500,

		RecentIDs: 1024,
	}
}

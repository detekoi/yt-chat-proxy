package altstream

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// Options carries test seams. Zero values mean production defaults.
type Options struct {
	Timings       *Timings
	StreamClient  *http.Client // SSE requests (no overall timeout)
	APIClient     *http.Client // sidebar requests
	WebhookClient *http.Client // webhook POSTs (per-attempt timeout is applied separately)
}

// Service is the AltStream ingest: store, connections, directory, delivery.
type Service struct {
	cfg        Config
	store      *Store
	manager    *Manager
	directory  *Directory
	dispatcher *Dispatcher

	adminMu sync.Mutex // serializes store changes with the Sync that follows
}

// NewService opens the store and builds the components. Nothing runs until Start.
func NewService(cfg Config, opts Options) (*Service, error) {
	if !cfg.Enabled() {
		return nil, fmt.Errorf("altstream: admin and webhook secrets are required")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	t := DefaultTimings()
	if opts.Timings != nil {
		t = *opts.Timings
	}
	store, err := OpenStore(cfg.StorePath)
	if err != nil {
		return nil, err
	}
	api := newAPIClient(cfg.APIBase, opts.StreamClient, opts.APIClient)
	requestLimiter := NewLimiter(t.RequestBurst, t.RequestInterval)
	connectLimiter := NewLimiter(t.ConnectBurst, t.ConnectInterval)

	s := &Service{cfg: cfg, store: store}
	s.dispatcher = newDispatcher(cfg.WebhookSecret, cfg.Callbacks, opts.WebhookClient, t)
	s.manager = newManager(api, connectLimiter, requestLimiter, s.credentialsFor, s.onStreamEvent, t)
	s.directory = newDirectory(api, requestLimiter, t, store.Channels, s.onStreamState)
	return s, nil
}

// Start launches connections for stored subscriptions and the directory poller.
func (s *Service) Start(ctx context.Context) {
	s.dispatcher.Start(ctx)
	s.manager.Start(ctx)
	s.adminMu.Lock()
	channels := s.store.Channels()
	s.manager.Sync(channels)
	s.adminMu.Unlock()
	go s.directory.Run(ctx)
	configured := []string{}
	for _, c := range consumers {
		if s.dispatcher.HasCallback(c) {
			configured = append(configured, c)
		}
	}
	slog.Info("altstream ingest started",
		"apiBase", s.cfg.APIBase, "channels", len(channels), "consumers", configured,
		"sharedReadToken", s.cfg.ReadToken != "")
}

// credentialsFor is the per-channel token order: the shared read token, then
// stored channel tokens, then no token at all.
func (s *Service) credentialsFor(channel string) []credential {
	var out []credential
	if s.cfg.ReadToken != "" {
		out = append(out, credential{class: CredShared, token: s.cfg.ReadToken})
	}
	for _, tok := range s.store.TokensFor(channel) {
		if tok != s.cfg.ReadToken {
			out = append(out, credential{class: CredChannel, token: tok})
		}
	}
	return append(out, credential{class: CredNone})
}

func (s *Service) onStreamEvent(ev rawEvent) {
	id := fmt.Sprintf("as:%s:%s:%s", ev.Channel, ev.Type, ev.EventID)
	s.deliver(ev.Channel, ev.Type, id, ev.Data, time.Now())
}

func (s *Service) onStreamState(channel, typ string, info StreamInfo, at time.Time) {
	data, err := json.Marshal(info)
	if err != nil {
		return
	}
	id := fmt.Sprintf("as:%s:%s:%d", channel, typ, at.Unix())
	s.deliver(channel, typ, id, data, at)
}

func (s *Service) deliver(channel, typ, id string, data json.RawMessage, at time.Time) {
	targets := s.store.ConsumersFor(channel)
	if len(targets) == 0 {
		return
	}
	env, err := buildEnvelope(id, typ, channel, data, at)
	if err != nil {
		slog.Error("altstream: build envelope failed", "channel", channel, "type", typ, "err", err)
		return
	}
	for _, c := range targets {
		s.dispatcher.Enqueue(c, env)
	}
}

// Status is the /health "altstream" section. It never contains tokens.
type Status struct {
	Enabled       bool             `json:"enabled"`
	Consumers     map[string]bool  `json:"consumers"` // consumer -> callback configured
	SharedToken   bool             `json:"sharedReadToken"`
	Subscriptions int              `json:"subscriptions"`
	Channels      []ConnStatus     `json:"channels"`
	Directory     *DirectoryStatus `json:"directory"`
	Deliveries    []QueueStatus    `json:"deliveries"`
}

// DisabledStatus is the /health section when the feature is off.
func DisabledStatus() any { return map[string]bool{"enabled": false} }

func (s *Service) Status() Status {
	dir := s.directory.Status()
	cons := map[string]bool{}
	for _, c := range consumers {
		cons[c] = s.dispatcher.HasCallback(c)
	}
	return Status{
		Enabled:       true,
		Consumers:     cons,
		SharedToken:   s.cfg.ReadToken != "",
		Subscriptions: len(s.store.List()),
		Channels:      s.manager.Snapshot(),
		Directory:     &dir,
		Deliveries:    s.dispatcher.Snapshot(),
	}
}

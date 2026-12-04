package altstream

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// Synthetic stream event types.
const (
	TypeStreamOnline  = "stream.online"
	TypeStreamOffline = "stream.offline"
	TypeStreamUpdate  = "stream.update"
)

// StreamInfo is the "event" body of stream.* webhooks.
type StreamInfo struct {
	IsLive  bool    `json:"isLive"`
	Title   string  `json:"title"`
	Game    *string `json:"game"`
	Viewers int     `json:"viewers"`
}

// DirectoryStatus is the /health view of the sidebar poller.
type DirectoryStatus struct {
	LastPollAt   *time.Time `json:"lastPollAt,omitempty"`
	LastPages    int        `json:"lastPages"`
	LastError    string     `json:"lastErrorClass,omitempty"`
	LastErrorAt  *time.Time `json:"lastErrorAt,omitempty"`
	LiveChannels []string   `json:"liveChannels"`
}

type dirChannel struct {
	known  bool // observed at least once since subscribe or start
	live   bool
	info   StreamInfo
	misses int // consecutive "not live" polls while live
}

// Directory polls /api/sidebar and turns live-state changes of subscribed
// channels into stream.* events.
type Directory struct {
	api      *apiClient
	limiter  *Limiter
	t        Timings
	channels func() []string
	emit     func(channel, typ string, info StreamInfo, at time.Time)
	kick     chan struct{}

	mu       sync.Mutex
	state    map[string]*dirChannel
	status   DirectoryStatus
	lastPoll time.Time
}

const sidebarPageLimit = 50

func newDirectory(api *apiClient, limiter *Limiter, t Timings, channels func() []string, emit func(string, string, StreamInfo, time.Time)) *Directory {
	return &Directory{
		api:      api,
		limiter:  limiter,
		t:        t,
		channels: channels,
		emit:     emit,
		kick:     make(chan struct{}, 1),
		state:    map[string]*dirChannel{},
	}
}

// Kick asks for a poll soon (no sooner than DirectoryMinGap after the last).
func (d *Directory) Kick() {
	select {
	case d.kick <- struct{}{}:
	default:
	}
}

// Run polls until ctx ends.
func (d *Directory) Run(ctx context.Context) {
	d.poll(ctx)
	ticker := time.NewTicker(d.t.DirectoryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-d.kick:
			d.mu.Lock()
			wait := d.t.DirectoryMinGap - time.Since(d.lastPoll)
			d.mu.Unlock()
			if wait > 0 {
				t := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					t.Stop()
					return
				case <-t.C:
				}
			}
		}
		d.poll(ctx)
	}
}

// Status returns the poller status.
func (d *Directory) Status() DirectoryStatus {
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.status
	st.LiveChannels = []string{}
	for login, ch := range d.state {
		if ch.live {
			st.LiveChannels = append(st.LiveChannels, login)
		}
	}
	return st
}

// IsLive reports the last known live state of a subscribed channel.
func (d *Directory) IsLive(channel string) (live bool, known bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	ch := d.state[channel]
	if ch == nil || !ch.known {
		return false, false
	}
	return ch.live, true
}

type pendingStreamEvent struct {
	channel string
	typ     string
	info    StreamInfo
}

func (d *Directory) poll(ctx context.Context) {
	subs := d.channels()
	if len(subs) == 0 {
		d.mu.Lock()
		d.state = map[string]*dirChannel{}
		d.mu.Unlock()
		return
	}
	live, pages, err := d.fetchLive(ctx)
	now := time.Now()
	d.mu.Lock()
	d.lastPoll = now
	if err != nil {
		if ctx.Err() == nil {
			d.status.LastError = classifyStreamError(err)
			d.status.LastErrorAt = &now
			slog.Warn("altstream: sidebar poll failed", "err", err, "pages", pages)
		}
		d.mu.Unlock()
		return
	}
	d.status.LastPollAt = &now
	d.status.LastPages = pages
	events := d.diffLocked(subs, live)
	d.mu.Unlock()

	for _, ev := range events {
		slog.Info("altstream: stream state change", "channel", ev.channel, "type", ev.typ, "title", ev.info.Title)
		d.emit(ev.channel, ev.typ, ev.info, now)
	}
}

// fetchLive pages through the sidebar and returns the live channels. It
// stops at a page with no live channel (live channels are listed first), or
// when the pagination says there is no more. Any failed page fails the poll,
// so a partial list is never mistaken for channels going offline.
func (d *Directory) fetchLive(ctx context.Context) (map[string]StreamInfo, int, error) {
	live := map[string]StreamInfo{}
	maxPages := d.t.DirectoryMaxPages
	if maxPages < 1 {
		maxPages = 1
	}
	pages := 0
	for page := 1; page <= maxPages; page++ {
		if err := d.limiter.Wait(ctx); err != nil {
			return nil, pages, err
		}
		p, err := d.api.sidebar(ctx, page, sidebarPageLimit)
		if err != nil {
			return nil, pages, err
		}
		pages++
		liveOnPage := 0
		for _, ch := range p.Channels {
			if !ch.IsLive {
				continue
			}
			liveOnPage++
			login := ch.login()
			if login == "" {
				continue
			}
			live[login] = StreamInfo{IsLive: true, Title: string(ch.Title), Game: ch.game(), Viewers: int(ch.Viewers)}
		}
		if liveOnPage == 0 || len(p.Channels) == 0 {
			break
		}
		if hm := p.Pagination.HasMore; hm != nil {
			if !*hm {
				break
			}
		} else if tp := int(p.Pagination.TotalPages); tp > 0 {
			if page >= tp {
				break
			}
		} else if len(p.Channels) < sidebarPageLimit {
			break
		}
	}
	return live, pages, nil
}

func (d *Directory) diffLocked(subs []string, live map[string]StreamInfo) []pendingStreamEvent {
	var out []pendingStreamEvent
	want := map[string]bool{}
	offlineAfter := d.t.OfflineAfter
	if offlineAfter < 1 {
		offlineAfter = 1
	}
	for _, login := range subs {
		want[login] = true
		st := d.state[login]
		if st == nil {
			st = &dirChannel{}
			d.state[login] = st
		}
		cur, isLive := live[login]
		if !st.known {
			// First observation: announce a live stream so a restarted bot learns
			// the state, but never announce offline for a channel not seen live.
			st.known = true
			if isLive {
				st.live = true
				st.info = cur
				out = append(out, pendingStreamEvent{login, TypeStreamOnline, cur})
			}
			continue
		}
		switch {
		case isLive && !st.live:
			st.live, st.info, st.misses = true, cur, 0
			out = append(out, pendingStreamEvent{login, TypeStreamOnline, cur})
		case isLive:
			changed := cur.Title != st.info.Title || !sameGame(cur.Game, st.info.Game)
			st.info, st.misses = cur, 0
			if changed {
				out = append(out, pendingStreamEvent{login, TypeStreamUpdate, cur})
			}
		case st.live:
			st.misses++
			if st.misses >= offlineAfter {
				off := st.info
				off.IsLive = false
				off.Viewers = 0
				st.live, st.misses = false, 0
				out = append(out, pendingStreamEvent{login, TypeStreamOffline, off})
			}
		}
	}
	for login := range d.state {
		if !want[login] {
			delete(d.state, login)
		}
	}
	return out
}

func sameGame(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

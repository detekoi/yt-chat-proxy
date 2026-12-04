package altstream

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Subscription says that a consumer wants the events of one channel.
// BotToken is optional; it is never logged and never returned by the API.
type Subscription struct {
	Consumer  string    `json:"consumer"`
	Channel   string    `json:"channel"`
	BotToken  string    `json:"botToken,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

type subKey struct {
	consumer string
	channel  string
}

type storeFile struct {
	Version       int            `json:"version"`
	Subscriptions []Subscription `json:"subscriptions"`
}

// Store is the persistent subscription list. It is written atomically
// (temp file + rename, mode 0600) after every change.
type Store struct {
	mu   sync.Mutex
	path string // empty: memory only
	subs map[subKey]Subscription
	now  func() time.Time
}

var channelPattern = regexp.MustCompile(`^[a-z0-9_][a-z0-9_.-]{0,63}$`)

// normalizeChannel lowercases a login and strips a leading "@".
func normalizeChannel(raw string) (string, bool) {
	c := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "@"))
	return c, channelPattern.MatchString(c)
}

// validToken rejects tokens that could not be a header value.
func validToken(tok string) bool {
	if len(tok) == 0 || len(tok) > 512 {
		return false
	}
	for i := 0; i < len(tok); i++ {
		if tok[i] <= ' ' || tok[i] >= 0x7f {
			return false
		}
	}
	return true
}

// OpenStore loads the store from path. A missing file is an empty store; an
// unreadable or corrupt file is an error, so a later write cannot silently
// replace subscriptions that failed to load.
func OpenStore(path string) (*Store, error) {
	s := &Store{path: path, subs: map[subKey]Subscription{}, now: time.Now}
	if path == "" {
		return s, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read subscription store: %w", err)
	}
	var f storeFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("parse subscription store: %w", err)
	}
	for _, sub := range f.Subscriptions {
		ch, ok := normalizeChannel(sub.Channel)
		if !validConsumer(sub.Consumer) || !ok || (sub.BotToken != "" && !validToken(sub.BotToken)) {
			slog.Warn("altstream: skipping invalid stored subscription", "consumer", sub.Consumer, "channel", sub.Channel)
			continue
		}
		sub.Channel = ch
		s.subs[subKey{sub.Consumer, ch}] = sub
	}
	return s, nil
}

// Put inserts or updates a subscription. The token is optional: an empty
// token on an existing subscription keeps the stored one (to drop a stored
// token, delete the subscription and put it again). The call is idempotent:
// the same input twice writes once and keeps CreatedAt. changed reports
// whether anything was written.
func (s *Store) Put(consumer, channel, token string) (sub Subscription, created bool, changed bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := subKey{consumer, channel}
	prev, existed := s.subs[k]
	if existed && token == "" {
		token = prev.BotToken
	}
	if existed && prev.BotToken == token {
		return prev, false, false, nil
	}
	sub = Subscription{Consumer: consumer, Channel: channel, BotToken: token, CreatedAt: s.now().UTC()}
	if existed {
		sub.CreatedAt = prev.CreatedAt
	}
	s.subs[k] = sub
	if err := s.saveLocked(); err != nil {
		if existed {
			s.subs[k] = prev
		} else {
			delete(s.subs, k)
		}
		return Subscription{}, false, false, err
	}
	return sub, !existed, true, nil
}

// Delete removes a subscription. It reports whether one existed.
func (s *Store) Delete(consumer, channel string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := subKey{consumer, channel}
	prev, existed := s.subs[k]
	if !existed {
		return false, nil
	}
	delete(s.subs, k)
	if err := s.saveLocked(); err != nil {
		s.subs[k] = prev
		return false, err
	}
	return true, nil
}

// List returns all subscriptions sorted by channel, then consumer.
func (s *Store) List() []Subscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listLocked()
}

func (s *Store) listLocked() []Subscription {
	out := make([]Subscription, 0, len(s.subs))
	for _, sub := range s.subs {
		out = append(out, sub)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Channel != out[j].Channel {
			return out[i].Channel < out[j].Channel
		}
		return out[i].Consumer < out[j].Consumer
	})
	return out
}

// Channels returns the sorted set of channels with at least one subscription.
func (s *Store) Channels() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]bool{}
	var out []string
	for k := range s.subs {
		if !seen[k.channel] {
			seen[k.channel] = true
			out = append(out, k.channel)
		}
	}
	sort.Strings(out)
	return out
}

// ConsumersFor returns the consumers subscribed to channel, in fixed order.
func (s *Store) ConsumersFor(channel string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, c := range consumers {
		if _, ok := s.subs[subKey{c, channel}]; ok {
			out = append(out, c)
		}
	}
	return out
}

// TokensFor returns the distinct stored tokens for channel, sage first.
func (s *Store) TokensFor(channel string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, c := range consumers {
		sub, ok := s.subs[subKey{c, channel}]
		if !ok || sub.BotToken == "" {
			continue
		}
		dup := false
		for _, t := range out {
			if t == sub.BotToken {
				dup = true
			}
		}
		if !dup {
			out = append(out, sub.BotToken)
		}
	}
	return out
}

func (s *Store) saveLocked() error {
	if s.path == "" {
		return nil
	}
	data, err := json.MarshalIndent(storeFile{Version: 1, Subscriptions: s.listLocked()}, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.path, data, 0o600)
}

// writeFileAtomic writes to a temp file in the same directory, syncs it, and
// renames it over path, so a crash leaves either the old or the new file.
func writeFileAtomic(path string, data []byte, perm fs.FileMode) (err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create store dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if err = tmp.Chmod(perm); err != nil {
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if _, err = tmp.Write(data); err != nil {
		return fmt.Errorf("write temp file: %w", err)
	}
	if err = tmp.Sync(); err != nil {
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err = os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename temp file: %w", err)
	}
	if d, derr := os.Open(dir); derr == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

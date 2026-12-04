package altstream

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// HeaderAdminSecret authenticates the admin API.
const HeaderAdminSecret = "X-Wildcat-Admin-Secret"

// AdminHandler serves the subscription API under /altstream/. It sets no
// CORS headers: it is meant for server-to-server calls only.
func (s *Service) AdminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /altstream/subscriptions/{consumer}/{channel}", s.handlePut)
	mux.HandleFunc("DELETE /altstream/subscriptions/{consumer}/{channel}", s.handleDelete)
	mux.HandleFunc("GET /altstream/subscriptions", s.handleList)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !secretMatches(r.Header.Get(HeaderAdminSecret), s.cfg.AdminSecret) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// secretMatches compares in constant time. Hashing first makes the compare
// independent of the lengths too.
func secretMatches(got, want string) bool {
	if got == "" || want == "" {
		return false
	}
	g := sha256.Sum256([]byte(got))
	w := sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(g[:], w[:]) == 1
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("altstream: admin encode error", "err", err)
	}
}

func pathParams(w http.ResponseWriter, r *http.Request) (consumer, channel string, ok bool) {
	consumer = r.PathValue("consumer")
	if !validConsumer(consumer) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "consumer must be sage or tts"})
		return "", "", false
	}
	channel, valid := normalizeChannel(r.PathValue("channel"))
	if !valid {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid channel"})
		return "", "", false
	}
	return consumer, channel, true
}

type subscriptionView struct {
	Consumer   string    `json:"consumer"`
	Channel    string    `json:"channel"`
	CreatedAt  time.Time `json:"createdAt"`
	HasToken   bool      `json:"hasToken"`
	Connection string    `json:"connection"`
}

func (s *Service) view(sub Subscription) subscriptionView {
	return subscriptionView{
		Consumer:   sub.Consumer,
		Channel:    sub.Channel,
		CreatedAt:  sub.CreatedAt,
		HasToken:   sub.BotToken != "",
		Connection: s.manager.State(sub.Channel),
	}
}

func (s *Service) handlePut(w http.ResponseWriter, r *http.Request) {
	consumer, channel, ok := pathParams(w, r)
	if !ok {
		return
	}
	if !s.dispatcher.HasCallback(consumer) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "no callback configured for consumer"})
		return
	}
	var body struct {
		BotToken string `json:"botToken"`
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "body too large"})
		return
	}
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "body must be JSON"})
			return
		}
	}
	body.BotToken = strings.TrimSpace(body.BotToken)
	if body.BotToken != "" && !validToken(body.BotToken) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid botToken"})
		return
	}

	s.adminMu.Lock()
	hadConn := s.manager.State(channel) != ""
	sub, created, changed, err := s.store.Put(consumer, channel, body.BotToken)
	if err == nil {
		s.manager.Sync(s.store.Channels())
		if hadConn && changed && sub.BotToken != "" {
			s.manager.Wake(channel) // a new token may fix an auth error
		}
	}
	s.adminMu.Unlock()
	if err != nil {
		slog.Error("altstream: saving subscription failed", "consumer", consumer, "channel", channel, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not save subscription"})
		return
	}
	if created {
		s.directory.Kick()
		slog.Info("altstream: subscription added", "consumer", consumer, "channel", channel, "hasToken", sub.BotToken != "")
	} else if changed {
		slog.Info("altstream: subscription token updated", "consumer", consumer, "channel", channel)
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, s.view(sub))
}

func (s *Service) handleDelete(w http.ResponseWriter, r *http.Request) {
	consumer, channel, ok := pathParams(w, r)
	if !ok {
		return
	}
	s.adminMu.Lock()
	deleted, err := s.store.Delete(consumer, channel)
	if err == nil && deleted {
		s.dispatcher.Remove(consumer, channel)
		s.manager.Sync(s.store.Channels())
	}
	s.adminMu.Unlock()
	if err != nil {
		slog.Error("altstream: deleting subscription failed", "consumer", consumer, "channel", channel, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not save subscription"})
		return
	}
	if deleted {
		slog.Info("altstream: subscription removed", "consumer", consumer, "channel", channel)
	}
	writeJSON(w, http.StatusOK, map[string]any{"consumer": consumer, "channel": channel, "deleted": deleted})
}

func (s *Service) handleList(w http.ResponseWriter, r *http.Request) {
	subs := s.store.List()
	out := make([]subscriptionView, 0, len(subs))
	for _, sub := range subs {
		out = append(out, s.view(sub))
	}
	writeJSON(w, http.StatusOK, map[string]any{"subscriptions": out})
}

var errDisabled = errors.New("altstream disabled")

// DisabledHandler answers every admin route with 503.
func DisabledHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": errDisabled.Error()})
	})
}

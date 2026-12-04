package altstream

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func newAdminService(t *testing.T, callbacks map[string]string) *Service {
	t.Helper()
	tm := fastTimings()
	svc, err := NewService(Config{
		APIBase: "http://127.0.0.1:1", AdminSecret: "admin-secret", WebhookSecret: "hook-secret",
		Callbacks: callbacks, StorePath: filepath.Join(t.TempDir(), "subs.json"),
	}, Options{Timings: &tm})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func adminDo(h http.Handler, method, path, secret, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if secret != "" {
		req.Header.Set(HeaderAdminSecret, secret)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestAdminRejectsMissingOrWrongSecret(t *testing.T) {
	svc := newAdminService(t, map[string]string{ConsumerSage: "http://x.invalid/cb"})
	h := svc.AdminHandler()
	for _, secret := range []string{"", "wrong", "admin-secret-but-longer"} {
		for _, req := range [][2]string{
			{"GET", "/altstream/subscriptions"},
			{"PUT", "/altstream/subscriptions/sage/elouyn"},
			{"DELETE", "/altstream/subscriptions/sage/elouyn"},
		} {
			rr := adminDo(h, req[0], req[1], secret, `{"botToken":"as_bot_x"}`)
			if rr.Code != http.StatusUnauthorized {
				t.Errorf("%s %s with secret %q: expected 401, got %d", req[0], req[1], secret, rr.Code)
			}
		}
	}
	if len(svc.store.List()) != 0 {
		t.Error("an unauthorized request changed the store")
	}
}

func TestAdminSubscriptionLifecycle(t *testing.T) {
	svc := newAdminService(t, map[string]string{ConsumerSage: "http://x.invalid/cb"})
	h := svc.AdminHandler()
	const secret = "admin-secret"

	if rr := adminDo(h, "PUT", "/altstream/subscriptions/bogus/elouyn", secret, `{}`); rr.Code != http.StatusBadRequest {
		t.Errorf("bad consumer: expected 400, got %d", rr.Code)
	}
	if rr := adminDo(h, "PUT", "/altstream/subscriptions/sage/bad%20name", secret, `{}`); rr.Code != http.StatusBadRequest {
		t.Errorf("bad channel: expected 400, got %d", rr.Code)
	}
	if rr := adminDo(h, "PUT", "/altstream/subscriptions/tts/elouyn", secret, `{}`); rr.Code != http.StatusServiceUnavailable {
		t.Errorf("unconfigured consumer: expected 503, got %d", rr.Code)
	}
	if rr := adminDo(h, "PUT", "/altstream/subscriptions/sage/elouyn", secret, `{"botToken":"has space"}`); rr.Code != http.StatusBadRequest {
		t.Errorf("bad token: expected 400, got %d", rr.Code)
	}

	rr := adminDo(h, "PUT", "/altstream/subscriptions/sage/Elouyn", secret, `{"botToken":"as_bot_secret123"}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create: expected 201, got %d: %s", rr.Code, rr.Body)
	}
	if strings.Contains(rr.Body.String(), "as_bot_secret123") {
		t.Error("PUT response leaked the token")
	}
	var created subscriptionView
	_ = json.Unmarshal(rr.Body.Bytes(), &created)
	if created.Channel != "elouyn" || !created.HasToken {
		t.Errorf("unexpected create response: %s", rr.Body)
	}

	rr = adminDo(h, "PUT", "/altstream/subscriptions/sage/elouyn", secret, `{"botToken":"as_bot_secret123"}`)
	var again subscriptionView
	_ = json.Unmarshal(rr.Body.Bytes(), &again)
	if rr.Code != http.StatusOK || !again.CreatedAt.Equal(created.CreatedAt) {
		t.Errorf("repeat PUT: expected 200 with same createdAt, got %d %s", rr.Code, rr.Body)
	}
	// Empty body is allowed (shared read token case).
	if rr := adminDo(h, "PUT", "/altstream/subscriptions/sage/publicchan", secret, ""); rr.Code != http.StatusCreated {
		t.Errorf("empty body: expected 201, got %d: %s", rr.Code, rr.Body)
	}

	rr = adminDo(h, "GET", "/altstream/subscriptions", secret, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("list: %d", rr.Code)
	}
	if strings.Contains(rr.Body.String(), "as_bot_secret123") || strings.Contains(rr.Body.String(), "botToken") {
		t.Errorf("list leaked a token: %s", rr.Body)
	}
	var list struct {
		Subscriptions []subscriptionView `json:"subscriptions"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &list)
	if len(list.Subscriptions) != 2 {
		t.Errorf("expected 2 subscriptions, got %s", rr.Body)
	}

	rr = adminDo(h, "DELETE", "/altstream/subscriptions/sage/elouyn", secret, "")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"deleted":true`) {
		t.Errorf("delete: %d %s", rr.Code, rr.Body)
	}
	rr = adminDo(h, "DELETE", "/altstream/subscriptions/sage/elouyn", secret, "")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"deleted":false`) {
		t.Errorf("repeat delete: %d %s", rr.Code, rr.Body)
	}
	if rr.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Error("admin routes must not set CORS headers")
	}
}

func TestDisabledHandler(t *testing.T) {
	rr := adminDo(DisabledHandler(), "GET", "/altstream/subscriptions", "x", "")
	if rr.Code != http.StatusServiceUnavailable {
		t.Errorf("expected 503, got %d", rr.Code)
	}
}

func TestConfigFromEnv(t *testing.T) {
	env := map[string]string{"ALTSTREAM_ADMIN_SECRET": " a\n", "ALTSTREAM_WEBHOOK_SECRET": "w"}
	cfg := ConfigFromEnv(func(k string) string { return env[k] })
	if !cfg.Enabled() || cfg.AdminSecret != "a" || cfg.APIBase != DefaultAPIBase || cfg.StorePath != DefaultStorePath {
		t.Errorf("unexpected config: %+v", cfg)
	}
	delete(env, "ALTSTREAM_WEBHOOK_SECRET")
	if ConfigFromEnv(func(k string) string { return env[k] }).Enabled() {
		t.Error("must be disabled without a webhook secret")
	}
	bad := Config{APIBase: DefaultAPIBase, Callbacks: map[string]string{ConsumerSage: "ftp://x"}}
	if bad.Validate() == nil {
		t.Error("expected invalid callback URL to fail validation")
	}
}

// End to end: subscribe both consumers through the admin API, receive a chat
// event and the stream.online state, and check both webhooks.
func TestServiceEndToEnd(t *testing.T) {
	subscribed := make(chan struct{})
	altstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/sidebar":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(sidebarJSON(false, liveChan("elouyn", "Live now", nil, 5))))
		case "/api/v2/chat/stream":
			sseHeaders(w)
			select {
			case <-subscribed: // both consumers must be subscribed before the event
			case <-r.Context().Done():
				return
			}
			sseWrite(w, ": ping\n\nid: 10492819\ndata: {\"id\":\"10492819\",\"type\":\"message\",\"message\":{\"text\":\"Great stream today!\"}}\n\n")
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer altstream.Close()

	type hook struct {
		mu   sync.Mutex
		reqs []received
	}
	hooks := map[string]*hook{ConsumerSage: {}, ConsumerTTS: {}}
	servers := map[string]*httptest.Server{}
	for name, h := range hooks {
		h := h
		servers[name] = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rec := &webhookRecorder{}
			rec.add(r)
			h.mu.Lock()
			h.reqs = append(h.reqs, rec.all()...)
			h.mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}))
		defer servers[name].Close()
	}

	tm := fastTimings()
	svc, err := NewService(Config{
		APIBase: altstream.URL, AdminSecret: "admin", WebhookSecret: "hook-secret",
		Callbacks: map[string]string{ConsumerSage: servers[ConsumerSage].URL, ConsumerTTS: servers[ConsumerTTS].URL},
		StorePath: filepath.Join(t.TempDir(), "subs.json"),
	}, Options{Timings: &tm})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.Start(ctx)

	h := svc.AdminHandler()
	for _, c := range []string{ConsumerSage, ConsumerTTS} {
		if rr := adminDo(h, "PUT", "/altstream/subscriptions/"+c+"/elouyn", "admin", `{"botToken":"as_bot_tok"}`); rr.Code != http.StatusCreated {
			t.Fatalf("subscribe %s: %d %s", c, rr.Code, rr.Body)
		}
	}
	close(subscribed)
	svc.directory.poll(ctx) // the startup poll ran before the subscriptions existed

	for name, hk := range hooks {
		hk := hk
		waitFor(t, name+" webhooks", func() bool {
			hk.mu.Lock()
			defer hk.mu.Unlock()
			return len(hk.reqs) >= 2
		})
		hk.mu.Lock()
		byType := map[string]received{}
		for _, r := range hk.reqs {
			var env struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(r.body, &env)
			byType[env.Type] = r
		}
		hk.mu.Unlock()

		msg, ok := byType["message"]
		if !ok {
			t.Fatalf("%s: no message webhook", name)
		}
		if id := msg.header.Get(HeaderEventID); id != "as:elouyn:message:10492819" {
			t.Errorf("%s: unexpected id %q", name, id)
		}
		mac := hmac.New(sha256.New, []byte("hook-secret"))
		mac.Write([]byte(msg.header.Get(HeaderEventID) + msg.header.Get(HeaderTimestamp)))
		mac.Write(msg.body)
		if msg.header.Get(HeaderSignature) != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
			t.Errorf("%s: bad signature", name)
		}
		if !strings.Contains(string(msg.body), `"event":{"id":"10492819","type":"message","message":{"text":"Great stream today!"}}`) {
			t.Errorf("%s: raw event not embedded: %s", name, msg.body)
		}

		online, ok := byType[TypeStreamOnline]
		if !ok {
			t.Fatalf("%s: no stream.online webhook", name)
		}
		if !strings.HasPrefix(online.header.Get(HeaderEventID), "as:elouyn:stream.online:") ||
			!strings.Contains(string(online.body), `"event":{"isLive":true,"title":"Live now","game":null,"viewers":5}`) {
			t.Errorf("%s: unexpected stream.online: %s", name, online.body)
		}
	}

	st := svc.Status()
	if !st.Enabled || len(st.Channels) != 1 || st.Channels[0].Credential != CredChannel || st.Subscriptions != 2 {
		t.Errorf("unexpected status: %+v", st)
	}
	b, _ := json.Marshal(st)
	if strings.Contains(string(b), "as_bot_tok") {
		t.Error("status leaked a token")
	}
}

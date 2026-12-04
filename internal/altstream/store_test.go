package altstream

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStorePersistenceRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "subs.json")

	s, err := OpenStore(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, created, _, err := s.Put(ConsumerSage, "elouyn", "as_bot_one"); err != nil || !created {
		t.Fatalf("put sage: created=%v err=%v", created, err)
	}
	if _, _, _, err := s.Put(ConsumerTTS, "elouyn", ""); err != nil {
		t.Fatalf("put tts: %v", err)
	}
	if _, _, _, err := s.Put(ConsumerTTS, "other", "as_bot_two"); err != nil {
		t.Fatalf("put other: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("expected mode 0600, got %o", perm)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Errorf("expected only the store file, found %d entries (temp file left?)", len(entries))
	}

	s2, err := OpenStore(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	subs := s2.List()
	if len(subs) != 3 {
		t.Fatalf("expected 3 subscriptions after reload, got %+v", subs)
	}
	if got := s2.TokensFor("elouyn"); len(got) != 1 || got[0] != "as_bot_one" {
		t.Errorf("unexpected tokens for elouyn: %v", got)
	}
	if got := s2.ConsumersFor("elouyn"); len(got) != 2 || got[0] != ConsumerSage || got[1] != ConsumerTTS {
		t.Errorf("unexpected consumers for elouyn: %v", got)
	}
	if got := s2.Channels(); len(got) != 2 || got[0] != "elouyn" || got[1] != "other" {
		t.Errorf("unexpected channels: %v", got)
	}

	if ok, err := s2.Delete(ConsumerTTS, "other"); !ok || err != nil {
		t.Fatalf("delete: ok=%v err=%v", ok, err)
	}
	s3, _ := OpenStore(path)
	if len(s3.List()) != 2 {
		t.Errorf("delete was not persisted: %+v", s3.List())
	}
}

func TestStorePutIsIdempotentAndKeepsToken(t *testing.T) {
	s, _ := OpenStore("")
	first, _, _, _ := s.Put(ConsumerSage, "chan", "tok_a")
	time.Sleep(2 * time.Millisecond)

	again, created, changed, _ := s.Put(ConsumerSage, "chan", "tok_a")
	if created || changed || !again.CreatedAt.Equal(first.CreatedAt) {
		t.Errorf("repeat put should change nothing: created=%v changed=%v", created, changed)
	}
	// An empty token keeps the stored one.
	kept, _, changed, _ := s.Put(ConsumerSage, "chan", "")
	if changed || kept.BotToken != "tok_a" {
		t.Errorf("empty token must keep stored token: changed=%v token=%q", changed, kept.BotToken)
	}
	updated, created, changed, _ := s.Put(ConsumerSage, "chan", "tok_b")
	if created || !changed || updated.BotToken != "tok_b" || !updated.CreatedAt.Equal(first.CreatedAt) {
		t.Errorf("token update wrong: %+v created=%v changed=%v", updated, created, changed)
	}
}

func TestStoreCorruptFileIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "subs.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenStore(path); err == nil {
		t.Fatal("expected an error for a corrupt store")
	}
}

func TestNormalizeChannel(t *testing.T) {
	cases := map[string]bool{"Elouyn": true, "@parfaitfair": true, "a_b-c.d": true, "": false, "bad/slash": false, "has space": false, "x:y": false}
	for in, want := range cases {
		if _, ok := normalizeChannel(in); ok != want {
			t.Errorf("normalizeChannel(%q) ok=%v, want %v", in, ok, want)
		}
	}
	if c, _ := normalizeChannel("@Elouyn"); c != "elouyn" {
		t.Errorf("expected lowercase without @, got %q", c)
	}
}

func TestLimiterSpacesRequests(t *testing.T) {
	l := NewLimiter(1, 20*time.Millisecond)
	ctx := context.Background()
	start := time.Now()
	for i := 0; i < 3; i++ {
		if err := l.Wait(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// burst 1, then two waits of ~20ms each.
	if elapsed := time.Since(start); elapsed < 35*time.Millisecond {
		t.Errorf("limiter did not space requests: %v", elapsed)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := l.Wait(cctx); err == nil {
		t.Error("expected error from cancelled context")
	}
}

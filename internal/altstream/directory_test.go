package altstream

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"
)

type fakeSidebar struct {
	mu        sync.Mutex
	pages     []string // JSON bodies, page 1 first
	requested []int
	fail      bool
}

func (f *fakeSidebar) set(pages ...string) {
	f.mu.Lock()
	f.pages = pages
	f.requested = nil
	f.mu.Unlock()
}

func (f *fakeSidebar) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	f.requested = append(f.requested, page)
	if f.fail {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if page < 1 || page > len(f.pages) {
		_, _ = w.Write([]byte(`{"channels":[],"pagination":{"hasMore":false}}`))
		return
	}
	_, _ = w.Write([]byte(f.pages[page-1]))
}

func sidebarJSON(hasMore bool, chans ...string) string {
	return fmt.Sprintf(`{"channels":[%s],"pagination":{"page":1,"limit":50,"hasMore":%v}}`, joinComma(chans), hasMore)
}

func joinComma(s []string) string {
	out := ""
	for i, v := range s {
		if i > 0 {
			out += ","
		}
		out += v
	}
	return out
}

func liveChan(username, title string, game *string, viewers int) string {
	g := "null"
	if game != nil {
		b, _ := json.Marshal(*game)
		g = string(b)
	}
	return fmt.Sprintf(`{"id":%q,"name":%q,"username":%q,"isLive":true,"viewers":%d,"game":%s,"title":%q,"isAdult":false}`,
		username, username, username, viewers, g, title)
}

func offChan(username string) string {
	return fmt.Sprintf(`{"id":%q,"username":%q,"isLive":false,"viewers":0,"game":null,"title":""}`, username, username)
}

type streamEvt struct {
	channel, typ string
	info         StreamInfo
}

func newTestDirectory(t *testing.T, sidebar *fakeSidebar, subs func() []string) (*Directory, *[]streamEvt) {
	t.Helper()
	srv := httptest.NewServer(sidebar)
	t.Cleanup(srv.Close)
	var events []streamEvt
	d := newDirectory(newAPIClient(srv.URL, nil, nil), nil, fastTimings(), subs,
		func(ch, typ string, info StreamInfo, _ time.Time) {
			events = append(events, streamEvt{ch, typ, info})
		})
	return d, &events
}

func strp(s string) *string { return &s }

func TestDirectoryDiff(t *testing.T) {
	sb := &fakeSidebar{}
	subs := []string{"alpha", "bravo", "charlie"}
	d, events := newTestDirectory(t, sb, func() []string { return subs })
	ctx := context.Background()
	take := func() []streamEvt {
		out := *events
		*events = nil
		return out
	}

	// Startup: alpha live -> online; bravo and charlie not live -> nothing.
	sb.set(sidebarJSON(false, liveChan("alpha", "Hello", strp("R.E.P.O."), 32), liveChan("zulu", "other", nil, 3), offChan("bravo")))
	d.poll(ctx)
	got := take()
	if len(got) != 1 || got[0].channel != "alpha" || got[0].typ != TypeStreamOnline {
		t.Fatalf("startup: expected one alpha online, got %+v", got)
	}
	if !got[0].info.IsLive || got[0].info.Title != "Hello" || *got[0].info.Game != "R.E.P.O." || got[0].info.Viewers != 32 {
		t.Errorf("startup info wrong: %+v", got[0].info)
	}

	// Viewers change only: nothing. Title change: update.
	sb.set(sidebarJSON(false, liveChan("alpha", "Hello", strp("R.E.P.O."), 40)))
	d.poll(ctx)
	if got := take(); len(got) != 0 {
		t.Fatalf("viewer change must not emit, got %+v", got)
	}
	sb.set(sidebarJSON(false, liveChan("alpha", "New title", strp("R.E.P.O."), 40)))
	d.poll(ctx)
	got = take()
	if len(got) != 1 || got[0].typ != TypeStreamUpdate || got[0].info.Title != "New title" {
		t.Fatalf("expected update, got %+v", got)
	}
	// Game becomes null while live: update.
	sb.set(sidebarJSON(false, liveChan("alpha", "New title", nil, 40)))
	d.poll(ctx)
	got = take()
	if len(got) != 1 || got[0].typ != TypeStreamUpdate || got[0].info.Game != nil {
		t.Fatalf("expected update for game change, got %+v", got)
	}

	// One missed poll (flap) then back: nothing.
	sb.set(sidebarJSON(false))
	d.poll(ctx)
	sb.set(sidebarJSON(false, liveChan("alpha", "New title", nil, 41)))
	d.poll(ctx)
	if got := take(); len(got) != 0 {
		t.Fatalf("single miss must not emit, got %+v", got)
	}

	// Two missed polls: offline, with last title and isLive=false. Bravo goes live.
	sb.set(sidebarJSON(false, liveChan("bravo", "B", nil, 1)))
	d.poll(ctx)
	got = take()
	if len(got) != 1 || got[0].channel != "bravo" || got[0].typ != TypeStreamOnline {
		t.Fatalf("expected bravo online, got %+v", got)
	}
	sb.set(sidebarJSON(false, liveChan("bravo", "B", nil, 1)))
	d.poll(ctx)
	got = take()
	if len(got) != 1 || got[0].channel != "alpha" || got[0].typ != TypeStreamOffline || got[0].info.IsLive || got[0].info.Title != "New title" {
		t.Fatalf("expected alpha offline, got %+v", got)
	}

	// A failed poll must not count as "not live".
	sb.mu.Lock()
	sb.fail = true
	sb.mu.Unlock()
	d.poll(ctx)
	d.poll(ctx)
	if got := take(); len(got) != 0 {
		t.Fatalf("failed polls must not emit, got %+v", got)
	}
	if st := d.Status(); st.LastError != "server_error" {
		t.Errorf("expected server_error in status, got %+v", st)
	}
	sb.mu.Lock()
	sb.fail = false
	sb.mu.Unlock()

	// A newly subscribed live channel gets stream.online on first sight.
	subs = append(subs, "delta")
	sb.set(sidebarJSON(false, liveChan("bravo", "B", nil, 1), liveChan("delta", "D", nil, 9)))
	d.poll(ctx)
	got = take()
	if len(got) != 1 || got[0].channel != "delta" || got[0].typ != TypeStreamOnline {
		t.Fatalf("expected delta online, got %+v", got)
	}
}

func TestDirectoryPagingStopsAtPageWithoutLiveChannels(t *testing.T) {
	sb := &fakeSidebar{}
	d, events := newTestDirectory(t, sb, func() []string { return []string{"late"} })
	sb.set(
		sidebarJSON(true, liveChan("a", "", nil, 9), liveChan("b", "", nil, 8)),
		sidebarJSON(true, liveChan("late", "found", nil, 1), offChan("c")),
		sidebarJSON(true, offChan("d"), offChan("e")),
		sidebarJSON(false, liveChan("never", "", nil, 1)),
	)
	d.poll(context.Background())
	sb.mu.Lock()
	requested := append([]int(nil), sb.requested...)
	sb.mu.Unlock()
	if len(requested) != 3 {
		t.Errorf("expected pages 1-3 to be requested, got %v", requested)
	}
	if len(*events) != 1 || (*events)[0].channel != "late" {
		t.Errorf("expected late online from page 2, got %+v", *events)
	}
}

func TestDirectoryNoRequestsWithoutSubscriptions(t *testing.T) {
	sb := &fakeSidebar{}
	d, _ := newTestDirectory(t, sb, func() []string { return nil })
	d.poll(context.Background())
	if len(sb.requested) != 0 {
		t.Errorf("expected no sidebar requests, got %v", sb.requested)
	}
}

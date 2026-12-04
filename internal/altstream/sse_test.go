package altstream

import (
	"io"
	"strings"
	"testing"
)

func readAll(t *testing.T, input string) ([]sseEvent, *sseReader) {
	t.Helper()
	r := newSSEReader(strings.NewReader(input))
	var out []sseEvent
	for {
		ev, err := r.Next()
		if err == io.EOF {
			return out, r
		}
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		out = append(out, ev)
	}
}

func TestSSEMultiLineDataCommentsAndIDs(t *testing.T) {
	input := ": welcome comment\n" +
		"retry: 3000\n" +
		"\n" + // block with no data: dropped
		"id: 7\n" +
		"event: message\n" +
		"data: {\"a\":1,\n" +
		"data:\"b\":2}\n" +
		"\n" +
		":keepalive\n" +
		"\n" +
		"data: no id here\n" +
		"\n" +
		"id\n" + // id field with no colon: empty id
		"data: x\n" +
		"\n" +
		"data: unterminated at EOF"

	events, r := readAll(t, input)
	if len(events) != 3 {
		t.Fatalf("expected 3 events, got %d: %+v", len(events), events)
	}
	first := events[0]
	if !first.HasID || first.ID != "7" || first.Event != "message" {
		t.Errorf("unexpected first event header: %+v", first)
	}
	if first.Data != "{\"a\":1,\n\"b\":2}" {
		t.Errorf("multi-line data not joined with newline: %q", first.Data)
	}
	if events[1].HasID || events[1].Event != "" || events[1].Data != "no id here" {
		t.Errorf("unexpected second event: %+v", events[1])
	}
	if !events[2].HasID || events[2].ID != "" {
		t.Errorf("expected empty id on third event: %+v", events[2])
	}
	// The last event ID buffer was reset by the bare "id" line.
	if r.lastEventID != "" {
		t.Errorf("expected empty last event id, got %q", r.lastEventID)
	}
}

func TestSSELineEndingsAndBOM(t *testing.T) {
	input := "\xef\xbb\xbfid: 1\r\ndata: crlf\r\n\r\nid: 2\rdata: cr\r\rdata: lf\n\n"
	events, r := readAll(t, input)
	if len(events) != 3 {
		t.Fatalf("expected 3 events, got %d: %+v", len(events), events)
	}
	if events[0].ID != "1" || events[0].Data != "crlf" {
		t.Errorf("CRLF/BOM event wrong: %+v", events[0])
	}
	if events[1].ID != "2" || events[1].Data != "cr" {
		t.Errorf("CR event wrong: %+v", events[1])
	}
	// No id field in the third block, but the buffer keeps the last one.
	if events[2].HasID || events[2].Data != "lf" || r.lastEventID != "2" {
		t.Errorf("LF event wrong: %+v (lastEventID %q)", events[2], r.lastEventID)
	}
}

func TestSSEFieldValueSpaceHandling(t *testing.T) {
	events, _ := readAll(t, "data:  two spaces\ndata:none\n\n")
	if len(events) != 1 || events[0].Data != " two spaces\nnone" {
		t.Fatalf("only one leading space must be stripped: %+v", events)
	}
}

func TestSplitEventData(t *testing.T) {
	if got := splitEventData(`{"id":"1"}`); len(got) != 1 {
		t.Errorf("single object: %v", got)
	}
	if got := splitEventData(`[{"id":"1"},{"id":"2"},3]`); len(got) != 2 {
		t.Errorf("array: %v", got)
	}
	for _, bad := range []string{"", "ping", "{broken", "42"} {
		if got := splitEventData(bad); got != nil {
			t.Errorf("expected nil for %q, got %v", bad, got)
		}
	}
}

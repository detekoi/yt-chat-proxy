package altstream

import (
	"bufio"
	"bytes"
	"io"
	"strings"
)

// sseEvent is one dispatched Server-Sent Event.
type sseEvent struct {
	ID    string // value of the id field inside this event block
	HasID bool   // whether this block had an id field
	Event string // event field ("" when absent)
	Data  string // data lines joined with "\n"
}

// sseReader parses a text/event-stream per the WHATWG HTML spec: lines end in
// LF, CRLF, or CR; lines starting with ":" are comments (keepalives); fields
// are id, event, data (repeated data lines join with "\n"), and retry
// (ignored, the Manager has its own backoff). A blank line dispatches the
// event; a block with no data line is dropped. lastEventID is the spec's
// "last event ID buffer": it persists across events until another id field.
type sseReader struct {
	sc          *bufio.Scanner
	lastEventID string
	started     bool
	// onLine runs for every line read, comments included (stall detection).
	onLine func()
}

const maxSSELine = 1 << 20

func newSSEReader(r io.Reader) *sseReader {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), maxSSELine)
	sc.Split(scanSSELines)
	return &sseReader{sc: sc}
}

// Next returns the next event, or an error (io.EOF at a clean end). An
// incomplete event at end of stream is discarded, as the spec requires.
func (r *sseReader) Next() (sseEvent, error) {
	var ev sseEvent
	var data strings.Builder
	hasData := false
	for r.sc.Scan() {
		line := r.sc.Text()
		if r.onLine != nil {
			r.onLine()
		}
		if !r.started {
			r.started = true
			line = strings.TrimPrefix(line, "\xef\xbb\xbf")
		}
		if line == "" {
			if !hasData {
				ev = sseEvent{}
				continue
			}
			ev.Data = strings.TrimSuffix(data.String(), "\n")
			return ev, nil
		}
		if line[0] == ':' {
			continue
		}
		field, value, found := strings.Cut(line, ":")
		if found {
			value = strings.TrimPrefix(value, " ")
		}
		switch field {
		case "event":
			ev.Event = value
		case "data":
			data.WriteString(value)
			data.WriteByte('\n')
			hasData = true
		case "id":
			if !strings.ContainsRune(value, 0) {
				ev.ID = value
				ev.HasID = true
				r.lastEventID = value
			}
		}
	}
	if err := r.sc.Err(); err != nil {
		return sseEvent{}, err
	}
	return sseEvent{}, io.EOF
}

// scanSSELines splits on LF, CRLF, or a lone CR.
func scanSSELines(data []byte, atEOF bool) (int, []byte, error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	if i := bytes.IndexAny(data, "\r\n"); i >= 0 {
		if data[i] == '\n' {
			return i + 1, data[:i], nil
		}
		if i+1 < len(data) {
			if data[i+1] == '\n' {
				return i + 2, data[:i], nil
			}
			return i + 1, data[:i], nil
		}
		if atEOF {
			return i + 1, data[:i], nil
		}
		return 0, nil, nil // CR at buffer end: need one more byte to know if LF follows
	}
	if atEOF {
		return len(data), data, nil
	}
	return 0, nil, nil
}

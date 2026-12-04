package altstream

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const userAgent = "yt-chat-proxy-altstream/1.0"

// apiClient is the only code that calls the AltStream API.
type apiClient struct {
	base   string
	stream *http.Client // no overall timeout: SSE responses stay open
	plain  *http.Client // sidebar requests
}

func newAPIClient(base string, stream, plain *http.Client) *apiClient {
	if stream == nil {
		stream = &http.Client{Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout: 15 * time.Second,
			// The Manager's watchdog (Timings.ConnectTimeout) bounds headers and
			// the first byte; this is only a backstop.
			ResponseHeaderTimeout: 60 * time.Second,
			ForceAttemptHTTP2:     true,
			MaxIdleConnsPerHost:   4,
		}}
	}
	if plain == nil {
		plain = &http.Client{Timeout: 15 * time.Second}
	}
	return &apiClient{base: strings.TrimRight(base, "/"), stream: stream, plain: plain}
}

// statusError is a non-2xx answer from AltStream.
type statusError struct {
	Status     int
	Message    string
	RetryAfter time.Duration
}

func (e *statusError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("altstream: HTTP %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("altstream: HTTP %d", e.Status)
}

func readStatusError(resp *http.Response) *statusError {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	se := &statusError{Status: resp.StatusCode, RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	var e struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &e) == nil {
		se.Message = e.Error
		if se.Message == "" {
			se.Message = e.Message
		}
	}
	if len(se.Message) > 200 {
		se.Message = se.Message[:200]
	}
	return se
}

func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// openStream starts GET /api/v2/chat/stream. The caller closes the body.
func (c *apiClient) openStream(ctx context.Context, channel, token, lastEventID string) (*http.Response, error) {
	u := c.base + "/api/v2/chat/stream?channel=" + url.QueryEscape(channel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("User-Agent", userAgent)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	resp, err := c.stream.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, readStatusError(resp)
	}
	return resp, nil
}

// flexString accepts a JSON string, number, or null.
type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || string(b) == "null" {
		*f = ""
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*f = flexString(s)
		return nil
	}
	*f = flexString(string(b))
	return nil
}

// flexInt accepts a JSON number, numeric string, or null.
type flexInt int

func (f *flexInt) UnmarshalJSON(b []byte) error {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	switch x := v.(type) {
	case float64:
		*f = flexInt(x)
	case string:
		n, _ := strconv.ParseFloat(strings.TrimSpace(x), 64)
		*f = flexInt(n)
	default:
		*f = 0
	}
	return nil
}

// flexBool accepts a JSON bool, "true"/"false", 0/1, or null.
type flexBool bool

func (f *flexBool) UnmarshalJSON(b []byte) error {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	switch x := v.(type) {
	case bool:
		*f = flexBool(x)
	case string:
		*f = flexBool(strings.EqualFold(x, "true"))
	case float64:
		*f = x != 0
	default:
		*f = false
	}
	return nil
}

type sidebarChannel struct {
	ID       flexString      `json:"id"`
	Name     flexString      `json:"name"`
	Username flexString      `json:"username"`
	IsLive   flexBool        `json:"isLive"`
	Viewers  flexInt         `json:"viewers"`
	Game     json.RawMessage `json:"game"`
	Title    flexString      `json:"title"`
}

// login is the channel key: username, else id, lowercased.
func (c sidebarChannel) login() string {
	if c.Username != "" {
		return strings.ToLower(string(c.Username))
	}
	return strings.ToLower(string(c.ID))
}

// game returns the game name or nil. It accepts a string or an object with a
// "name" field, since V2 is an early preview.
func (c sidebarChannel) game() *string {
	if len(c.Game) == 0 {
		return nil
	}
	var s string
	if json.Unmarshal(c.Game, &s) == nil {
		if s == "" {
			return nil
		}
		return &s
	}
	var o struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(c.Game, &o) == nil && o.Name != "" {
		return &o.Name
	}
	return nil
}

type sidebarPage struct {
	Channels   []sidebarChannel `json:"channels"`
	Pagination struct {
		Page       flexInt `json:"page"`
		Limit      flexInt `json:"limit"`
		Total      flexInt `json:"total"`
		TotalPages flexInt `json:"totalPages"`
		HasMore    *bool   `json:"hasMore"`
	} `json:"pagination"`
}

// sidebar fetches one page of GET /api/sidebar (no auth).
func (c *apiClient) sidebar(ctx context.Context, page, limit int) (*sidebarPage, error) {
	u := fmt.Sprintf("%s/api/sidebar?page=%d&limit=%d", c.base, page, limit)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.plain.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, readStatusError(resp)
	}
	var p sidebarPage
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&p); err != nil {
		return nil, fmt.Errorf("altstream: decode sidebar: %w", err)
	}
	return &p, nil
}

// Package cdp is a minimal Chrome DevTools Protocol client: HTTP for
// target management plus one websocket for the whole session (flattened
// target sessions multiplexed by sessionId). No Node, no downloads.
package cdp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"nhooyr.io/websocket"
)

// Target is one entry of /json/list.
type Target struct {
	ID                   string `json:"id"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	Type                 string `json:"type"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

// ListTargets returns all targets on the browser's DevTools endpoint.
func ListTargets(ctx context.Context, port int) ([]Target, error) {
	u := fmt.Sprintf("http://127.0.0.1:%d/json/list", port)
	req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out []Target
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// NewTab opens a fresh tab at startURL and returns its target.
func NewTab(ctx context.Context, port int, startURL string) (Target, error) {
	u := fmt.Sprintf("http://127.0.0.1:%d/json/new?%s", port, url.QueryEscape(startURL))
	req, _ := http.NewRequestWithContext(ctx, "PUT", u, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return Target{}, err
	}
	defer resp.Body.Close()
	var t Target
	if err := json.NewDecoder(resp.Body).Decode(&t); err != nil {
		return Target{}, err
	}
	return t, nil
}

type wireMsg struct {
	ID        int64           `json:"id,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// Client multiplexes one websocket across flattened sessions.
type Client struct {
	conn    *websocket.Conn
	mu      sync.Mutex
	pending map[int64]chan wireMsg
	next    atomic.Int64
}

// Dial opens the browser-level websocket.
func Dial(ctx context.Context, wsURL string) (*Client, error) {
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(50 << 20) // CDP screenshots/flight data dwarf the 32KB default
	c := &Client{conn: conn, pending: map[int64]chan wireMsg{}}
	go c.readLoop()
	return c, nil
}

func (c *Client) readLoop() {
	for {
		_, data, err := c.conn.Read(context.Background())
		if err != nil {
			return
		}
		var m wireMsg
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}
		if m.ID == 0 {
			continue // event broadcast; sessions poll state instead
		}
		c.mu.Lock()
		ch, ok := c.pending[m.ID]
		if ok {
			delete(c.pending, m.ID)
		}
		c.mu.Unlock()
		if ok {
			select {
			case ch <- m:
			default:
			}
		}
	}
}

// Call sends a method and waits for its reply (60s cap).
func (c *Client) Call(ctx context.Context, method string, params map[string]any, sessionID string) (json.RawMessage, error) {
	id := c.next.Add(1)
	ch := make(chan wireMsg, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	msg := map[string]any{"id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	if sessionID != "" {
		msg["sessionId"] = sessionID
	}
	raw, _ := json.Marshal(msg)
	ctx2, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if err := c.conn.Write(ctx2, websocket.MessageText, raw); err != nil {
		return nil, err
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return nil, fmt.Errorf("cdp %s: %s", method, m.Error.Message)
		}
		return m.Result, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(60 * time.Second):
		return nil, fmt.Errorf("cdp %s: timeout", method)
	}
}

// Close the socket.
func (c *Client) Close() error { return c.conn.Close(websocket.StatusNormalClosure, "") }

// Session is one attached flattened target.
type Session struct {
	C  *Client
	ID string
}

// AttachTo attaches to targetID and enables Page+Runtime (+Network).
func AttachTo(ctx context.Context, c *Client, targetID string) (*Session, error) {
	raw, err := c.Call(ctx, "Target.attachToTarget", map[string]any{
		"targetId": targetID, "flatten": true,
	}, "")
	if err != nil {
		return nil, err
	}
	var att struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &att); err != nil {
		return nil, err
	}
	s := &Session{C: c, ID: att.SessionID}
	for _, m := range []string{"Page.enable", "Runtime.enable", "Network.enable"} {
		if _, err := s.Call(ctx, m, nil); err != nil {
			return nil, fmt.Errorf("%s: %w", m, err)
		}
	}
	return s, nil
}

// Call invokes a domain method inside this session.
func (s *Session) Call(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	return s.C.Call(ctx, method, params, s.ID)
}

// Evaluate runs JS and returns the by-value result (nil for undefined).
func (s *Session) Evaluate(ctx context.Context, expr string) (any, error) {
	raw, err := s.Call(ctx, "Runtime.evaluate", map[string]any{
		"expression": expr, "returnByValue": true, "awaitPromise": true,
	})
	if err != nil {
		return nil, err
	}
	var res struct {
		Result struct {
			Value *json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *json.RawMessage `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	if res.ExceptionDetails != nil {
		return nil, fmt.Errorf("js exception")
	}
	if res.Result.Value == nil {
		return nil, nil
	}
	var v any
	if err := json.Unmarshal(*res.Result.Value, &v); err != nil {
		return string(*res.Result.Value), nil
	}
	return v, nil
}

// EvalString evaluates JS expected to return a string.
func (s *Session) EvalString(ctx context.Context, expr string) (string, error) {
	v, err := s.Evaluate(ctx, expr)
	if err != nil {
		return "", err
	}
	if v == nil {
		return "", nil
	}
	if sv, ok := v.(string); ok {
		return sv, nil
	}
	return fmt.Sprint(v), nil
}

// Navigate loads url and sleeps wait.
func (s *Session) Navigate(ctx context.Context, url string, wait time.Duration) error {
	if _, err := s.Call(ctx, "Page.navigate", map[string]any{"url": url}); err != nil {
		return err
	}
	time.Sleep(wait)
	return nil
}

// Screenshot captures beyond the viewport to path.
func (s *Session) Screenshot(ctx context.Context, path string) error {
	raw, err := s.Call(ctx, "Page.captureScreenshot", map[string]any{
		"format": "png", "captureBeyondViewport": true,
	})
	if err != nil {
		return err
	}
	var r struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return err
	}
	b, err := base64.StdEncoding.DecodeString(r.Data)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

// Click dispatches a real trusted mouse press+release at viewport coords.
func (s *Session) Click(ctx context.Context, x, y int) error {
	for _, typ := range []string{"mousePressed", "mouseReleased"} {
		if _, err := s.Call(ctx, "Input.dispatchMouseEvent", map[string]any{
			"type": typ, "x": x, "y": y, "button": "left", "clickCount": 1,
		}); err != nil {
			return err
		}
		if typ == "mousePressed" {
			time.Sleep(80 * time.Millisecond)
		}
	}
	return nil
}

// KeyPress sends one trusted key (keyDown with text + keyUp), producing
// real keyboard input rather than programmatic value sets.
func (s *Session) KeyPress(ctx context.Context, ch rune) error {
	code := keyCode(ch)
	text := string(ch)
	vk := windowsVK(ch)
	if _, err := s.Call(ctx, "Input.dispatchKeyEvent", map[string]any{
		"type": "keyDown", "text": text, "unmodifiedText": text,
		"key": text, "code": code,
		"windowsVirtualKeyCode": vk, "nativeVirtualKeyCode": vk,
	}); err != nil {
		return err
	}
	_, err := s.Call(ctx, "Input.dispatchKeyEvent", map[string]any{
		"type": "keyUp", "key": text, "code": code,
		"windowsVirtualKeyCode": vk, "nativeVirtualKeyCode": vk,
	})
	return err
}

// PressKey sends a non-text key (Tab, Enter, Escape, Backspace).
func (s *Session) PressKey(ctx context.Context, key string) error {
	codes := map[string]int{"Tab": 9, "Enter": 13, "Escape": 27, "Backspace": 8}
	code := codes[key]
	text := "\r"
	typ := "keyDown"
	if key == "Tab" {
		typ, text = "rawKeyDown", ""
	}
	if _, err := s.Call(ctx, "Input.dispatchKeyEvent", map[string]any{
		"type": typ, "key": key, "code": key, "text": text,
		"windowsVirtualKeyCode": code, "nativeVirtualKeyCode": code,
	}); err != nil {
		return err
	}
	_, err := s.Call(ctx, "Input.dispatchKeyEvent", map[string]any{
		"type": "keyUp", "key": key, "code": key,
		"windowsVirtualKeyCode": code, "nativeVirtualKeyCode": code,
	})
	return err
}

func keyCode(ch rune) string {
	switch {
	case ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z':
		u := ch
		if u >= 'a' {
			u -= 32
		}
		return "Key" + string(u)
	case ch >= '0' && ch <= '9':
		return "Digit" + string(ch)
	}
	switch ch {
	case ' ':
		return "Space"
	case '.':
		return "Period"
	case '@':
		return "Digit2"
	case '-':
		return "Minus"
	case '_':
		return "Minus"
	}
	return "Unidentified"
}

// windowsVK maps a character to its Windows virtual-key code. Using
// ord(ch) here is wrong for punctuation (ord('.')=46 is VK_DELETE);
// the physical key's VK is what Chrome expects.
func windowsVK(ch rune) int {
	switch {
	case ch >= 'a' && ch <= 'z':
		return int(ch - 'a' + 'A')
	case ch >= 'A' && ch <= 'Z':
		return int(ch)
	case ch >= '0' && ch <= '9':
		return int(ch)
	}
	switch ch {
	case ' ':
		return 32
	case '.':
		return 190
	case '@':
		return 50 // Digit2 physical key
	case '-':
		return 189
	case '_':
		return 189
	case '/':
		return 191
	}
	return int(ch)
}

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
	"strings"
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
	// events buffers recent broadcast events (ID==0: console, log, network
	// noise). Capped ring for post-mortem diagnosis (blocked frames, CSP,
	// failed XHR). Read with Events().
	events []wireMsg
	// proxyAuth, when set, auto-answers proxy authentication challenges
	// (Fetch.authRequired with source Proxy). Creds never hit flags/logs:
	// Chrome can't parse inline user:pass@socks5://, so auth arrives here.
	proxyAuth *ProxyCreds
}

// ProxyCreds carries proxy credentials for CDP-delivered auth.
type ProxyCreds struct {
	Username string
	Password string
}

// SetProxyAuth arms auto-answer for proxy auth challenges.
func (c *Client) SetProxyAuth(username, password string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.proxyAuth = &ProxyCreds{Username: username, Password: password}
}

// Events returns a copy of buffered broadcast events.
func (c *Client) Events() []wireMsg {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]wireMsg, len(c.events))
	copy(out, c.events)
	return out
}

// NetworkEvents extracts request/response network events mentioning substr
// (cap n). Proves whether a URL was even attempted (loadingFailed vs never).
func (c *Client) NetworkEvents(substr string, n int) []string {
	var out []string
	for _, m := range c.Events() {
		if len(m.Method) < 8 || m.Method[:7] != "Network" {
			continue
		}
		s := string(m.Params)
		if !strings.Contains(s, substr) {
			continue
		}
		if len(s) > 250 {
			s = s[:250]
		}
		out = append(out, m.Method+": "+s)
		if len(out) >= n {
			break
		}
	}
	return out
}

// ConsoleErrors extracts readable console/log/exception lines (cap n).
func (c *Client) ConsoleErrors(n int) []string {
	var out []string
	for _, m := range c.Events() {
		switch m.Method {
		case "Log.entryAdded", "Runtime.consoleAPICalled", "Runtime.exceptionThrown":
			s := string(m.Params)
			if len(s) > 300 {
				s = s[:300]
			}
			out = append(out, m.Method+": "+s)
		}
		if len(out) >= n*3 {
			break
		}
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}

// answerProxyAuth responds to a proxy auth challenge. Only answers when
// the challenge source is a proxy (never server auth — different trust
// domain). requestId-scoped: other requests are unaffected.
func (c *Client) answerProxyAuth(m wireMsg, auth *ProxyCreds) {
	var ev struct {
		RequestID     string `json:"requestId"`
		AuthChallenge struct {
			Source string `json:"source"`
		} `json:"authChallenge"`
	}
	if err := json.Unmarshal(m.Params, &ev); err != nil {
		return
	}
	// Flattened sessions carry sessionId at MESSAGE level, not in params.
	evSession := m.SessionID
	if ev.AuthChallenge.Source != "" && ev.AuthChallenge.Source != "Proxy" {
		return
	}
	params := map[string]any{
		"requestId": ev.RequestID,
		"authChallengeResponse": map[string]any{
			"response": "ProvideCredentials",
			"username": auth.Username,
			"password": auth.Password,
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := c.Call(ctx, "Fetch.continueWithAuth", params, evSession); err != nil {
		c.mu.Lock()
		c.events = append(c.events, wireMsg{Method: "proxy.authError", Params: json.RawMessage(`"continueWithAuth failed"`)})
		c.mu.Unlock()
		return
	}
	c.mu.Lock()
	c.events = append(c.events, wireMsg{Method: "proxy.authAnswered", Params: json.RawMessage(`"credentials provided"`)})
	c.mu.Unlock()
}

// continuePausedRequest releases a non-auth paused request untouched.
// sessionId lives at message level in flattened mode (not in params).
func (c *Client) continuePausedRequest(m wireMsg, requestID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, _ = c.Call(ctx, "Fetch.continueRequest", map[string]any{
		"requestId": requestID,
	}, m.SessionID)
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
			// event broadcast: buffer recent ones for diagnosis.
			c.mu.Lock()
			c.events = append(c.events, m)
			if len(c.events) > 4000 {
				c.events = c.events[len(c.events)-4000:]
			}
			auth := c.proxyAuth
			c.mu.Unlock()
			// Proxy auth challenges must be answered synchronously-ish:
			// the request stalls until continueWithAuth. Handle off the
			// read loop so a slow answer never blocks other traffic.
			if m.Method == "Fetch.authRequired" && auth != nil {
				go c.answerProxyAuth(m, auth)
			}
			// Fetch.enable with handleAuthRequests pauses EVERY request
			// (requestPaused) until continued — without this passthrough
			// the page never loads at all. Auth flows via authRequired;
			// everything else continues untouched.
			if m.Method == "Fetch.requestPaused" {
				var ev struct {
					RequestID string `json:"requestId"`
				}
				if err := json.Unmarshal(m.Params, &ev); err == nil && ev.RequestID != "" {
					go c.continuePausedRequest(m, ev.RequestID)
				}
			}
			continue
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

// Call sends a method and waits for its reply (150s cap: heavy
// real-profile copies commit first navigation slowly — extension state,
// component updates, ~1GB state restore. 60s killed healthy loads).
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
	ctx2, cancel := context.WithTimeout(ctx, 150*time.Second)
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
	case <-time.After(150 * time.Second):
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
	for _, m := range []string{"Page.enable", "Runtime.enable", "Network.enable", "Log.enable"} {
		if _, err := s.Call(ctx, m, nil); err != nil {
			return nil, fmt.Errorf("%s: %w", m, err)
		}
	}
	// Fetch domain in auth-only mode: pauses solely for auth challenges
	// (proxy credentials); all other traffic flows untouched. Enabled on
	// BOTH the page session and the browser level: proxy handshakes happen
	// below Page context (browser-level events), page navigations above.
	for _, sid := range []string{s.ID, ""} {
		if _, err := c.Call(ctx, "Fetch.enable", map[string]any{
			"handleAuthRequests": true,
		}, sid); err != nil {
			return nil, fmt.Errorf("Fetch.enable: %w", err)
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

// EvaluateIn runs JS inside an execution context (e.g. an isolated world
// created for a specific frame) and returns the by-value result.
func (s *Session) EvaluateIn(ctx context.Context, contextID float64, expr string) (any, error) {
	raw, err := s.Call(ctx, "Runtime.evaluate", map[string]any{
		"expression": expr, "returnByValue": true, "awaitPromise": true,
		"contextId": contextID,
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

// EvalStringIn evaluates JS expected to return a string, in a context.
func (s *Session) EvalStringIn(ctx context.Context, contextID float64, expr string) (string, error) {
	v, err := s.EvaluateIn(ctx, contextID, expr)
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

// FrameTree returns the raw Page.getFrameTree payload.
func (s *Session) FrameTree(ctx context.Context) (json.RawMessage, error) {
	return s.Call(ctx, "Page.getFrameTree", nil)
}

// SetFileInputFiles sets files on an <input type=file> matched by a JS
// expression evaluating to the element. CDP DOM.setFileInputFiles bypasses
// the native chooser (which keyboard events can't drive). Paths must exist
// on the machine running Chrome.
func (s *Session) SetFileInputFiles(ctx context.Context, inputExpr string, paths []string) error {
	v, err := s.Evaluate(ctx, `(function(){`+`
	  var el=(`+inputExpr+`);
	  if(!el||!el.tagName||el.tagName!=='INPUT')return null;
	`+`
	  // Resolve to a backend node id for DOM.setFileInputFiles.
	  return true;
	})()`)
	if err != nil {
		return err
	}
	if v == nil {
		return fmt.Errorf("file input not found")
	}
	// Get objectId then backend node id via DOM.describeNode.
	raw, err := s.Call(ctx, "Runtime.evaluate", map[string]any{
		"expression": inputExpr, "returnByValue": false,
	})
	if err != nil {
		return err
	}
	var res struct {
		Result struct {
			ObjectID string `json:"objectId"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.Result.ObjectID == "" {
		return fmt.Errorf("file input object id: %v", err)
	}
	raw, err = s.Call(ctx, "DOM.describeNode", map[string]any{"objectId": res.Result.ObjectID})
	if err != nil {
		return err
	}
	var desc struct {
		Node struct {
			BackendNodeID float64 `json:"backendNodeId"`
		} `json:"node"`
	}
	if err := json.Unmarshal(raw, &desc); err != nil || desc.Node.BackendNodeID == 0 {
		return fmt.Errorf("file input backend node: %v", err)
	}
	_, err = s.Call(ctx, "DOM.setFileInputFiles", map[string]any{
		"files": paths, "backendNodeId": desc.Node.BackendNodeID,
	})
	return err
}

// DeheadlessUA replaces the HeadlessChrome UA token with Chrome, both on
// the wire and in navigator. headless=new on the real channel still brands
// requests HeadlessChrome/… — a trivial server-side bot tell (Meta billing
// suspects). Derived from the live UA so the version always matches.
func (s *Session) DeheadlessUA(ctx context.Context) (string, error) {
	ua, err := s.EvalString(ctx, "navigator.userAgent")
	if err != nil {
		return "", err
	}
	fixed := strings.Replace(ua, "HeadlessChrome", "Chrome", 1)
	if fixed == ua {
		return ua, nil // already headed-styled
	}
	_, err = s.Call(ctx, "Emulation.setUserAgentOverride", map[string]any{
		"userAgent": fixed,
	})
	if err != nil {
		return "", err
	}
	return fixed, nil
}

// CreateIsolatedWorld creates an isolated JS world for frameID and returns
// its execution context id. CDP-privileged: works even in sandboxed frames
// where contentDocument is opaque to page script.
func (s *Session) CreateIsolatedWorld(ctx context.Context, frameID string) (float64, error) {
	raw, err := s.Call(ctx, "Page.createIsolatedWorld", map[string]any{
		"frameId": frameID, "grantUniversalAccess": true,
	})
	if err != nil {
		return 0, err
	}
	var res struct {
		ExecutionContextID float64 `json:"executionContextId"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return 0, err
	}
	return res.ExecutionContextID, nil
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

// Refresh reloads the current tab and sleeps wait. Hung/wedged tabs
// (mid-navigation, stale render) unstick on refresh — recover in the
// SAME window, never abandon it (user-verified).
func (s *Session) Refresh(ctx context.Context, wait time.Duration) error {
	if _, err := s.Call(ctx, "Page.reload", map[string]any{}); err != nil {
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

// HoverClick moves the mouse to viewport coords first, then presses.
// Some Comet menus ignore press/release without a prior mouseMoved —
// verified live on the Meta account chip: press/release alone never
// opens it, hover+press does.
func (s *Session) HoverClick(ctx context.Context, x, y int) error {
	return s.HumanClick(ctx, x, y)
}

// HumanClick moves the mouse to viewport coords along a human-like path
// (staged moves with dwell, not a single teleport), then presses. Risk
// engines score straight-line constant-velocity moves (plain CDP input)
// as synthetic; jittered multi-leg moves with variable dwell read as a
// human approach. Deterministic jitter from coords (no RNG in the hot
// path — reproducible per target, varied across targets).
func (s *Session) HumanClick(ctx context.Context, x, y int) error {
	move := func(mx, my int) error {
		_, err := s.Call(ctx, "Input.dispatchMouseEvent", map[string]any{
			"type": "mouseMoved", "x": mx, "y": my,
		})
		return err
	}
	// Approach: two legs via a jittered midpoint (up to ~90px off-axis),
	// dwell 120-260ms per leg. Skip legs that leave the viewport.
	jx := (x*37 + y*71) % 181
	jy := (x*53 + y*29) % 149
	mx, my := x/2+jx-90, y/2+jy-74
	if mx > 20 && my > 20 {
		if err := move(mx, my); err != nil {
			return err
		}
		time.Sleep(time.Duration(120+(jx%140)) * time.Millisecond)
	}
	qx, qy := (x+mx)/2+(jy-74)/2, (y+my)/2+(jx-90)/2
	if qx > 20 && qy > 20 && (qx != mx || qy != my) {
		if err := move(qx, qy); err != nil {
			return err
		}
		time.Sleep(time.Duration(120+(jy%120)) * time.Millisecond)
	}
	if err := move(x, y); err != nil {
		return err
	}
	time.Sleep(150 * time.Millisecond)
	return s.Click(ctx, x, y)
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

// PressKey sends a non-text key (Tab, Enter, Escape, Backspace, Delete).
func (s *Session) PressKey(ctx context.Context, key string) error {
	codes := map[string]int{"Tab": 9, "Enter": 13, "Escape": 27, "Backspace": 8, "Delete": 46}
	code, ok := codes[key]
	if !ok {
		return fmt.Errorf("unsupported key %q (supported: Tab, Enter, Escape, Backspace, Delete)", key)
	}
	// Only Enter produces text ("\r") — everything else must be raw:
	// sending text with a wrong key name previously made "-press
	// Delete" type a phantom ENTER (verified the hard way).
	text := ""
	typ := "rawKeyDown"
	if key == "Enter" {
		text, typ = "\r", "keyDown"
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

// usKeys maps printable-ASCII punctuation to its US-QWERTY physical key
// (DOM code + Windows VK). CRITICAL: windowsVK must NEVER fall back to
// ord(ch) — VK collisions turn a keystroke into a different key entirely:
// ord('$')=36=VK_HOME made Chrome drop the text insert AND perform HOME
// (cursor jumps to position 0), so every later char inserted at the FRONT —
// the 11-char password "Pepela22$22" materialized as "22Pepela22" (10
// chars, front-rotated) and Google rejected sign-in with "wrong password"
// for hours while the visible-7-char "re-enter the characters" captcha
// error masked it. ('!',' ' etc. collide with VK_PRIOR/VK_* similarly.)
// Verified with a keydown/input event logger on a scratch input.
var usKeys = map[rune]struct {
	code string
	vk   int
}{
	' ': {"Space", 32}, '!': {"Digit1", 49}, '@': {"Digit2", 50}, '#': {"Digit3", 51},
	'$': {"Digit4", 52}, '%': {"Digit5", 53}, '^': {"Digit6", 54}, '&': {"Digit7", 55},
	'*': {"Digit8", 56}, '(': {"Digit9", 57}, ')': {"Digit0", 48},
	'-': {"Minus", 189}, '_': {"Minus", 189}, '=': {"Equal", 187}, '+': {"Equal", 187},
	'[': {"BracketLeft", 219}, '{': {"BracketLeft", 219}, ']': {"BracketRight", 221}, '}': {"BracketRight", 221},
	'\\': {"Backslash", 220}, '|': {"Backslash", 220}, ';': {"Semicolon", 186}, ':': {"Semicolon", 186},
	'\'': {"Quote", 222}, '"': {"Quote", 222}, '`': {"Backquote", 192}, '~': {"Backquote", 192},
	',': {"Comma", 188}, '<': {"Comma", 188}, '.': {"Period", 190}, '>': {"Period", 190},
	'/': {"Slash", 191}, '?': {"Slash", 191},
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
	if k, ok := usKeys[ch]; ok {
		return k.code
	}
	// Unknown rune: text still carries the character (verified: '^' with
	// an undefined VK inserted fine), but the VK must be neutral (0), not
	// ord(ch) — see the usKeys comment.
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
	if k, ok := usKeys[ch]; ok {
		return k.vk
	}
	// NOT ord(ch): VK collisions (ord('$')=VK_HOME etc.) both drop the
	// text insert and fire the VK's action — see usKeys comment. 0 is a
	// neutral VK: Chrome then falls back to inserting event.text.
	return 0
}

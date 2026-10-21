package stealth

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/uchabokeria/autokey/automation/internal/cdp"
)

// extensionID derives the extension id the way Chrome does: for a
// --load-extension dir WITHOUT a "key" field in manifest.json, the id is
// the first 32 chars of the sha256 of... no — Chrome generates a stable
// id from the absolute path. That is unreproducible here, so instead:
// read the dir's manifest for a "key" field (store installs have it —
// the id IS the key hash); without it, match by manifest name against
// running extension targets' titles. Simplest robust path: return the
// manifest name; callers match targets by URL containing no component id
// AND title containing the name. For CapSolver the store id is stable
// (pgojnojmmhpofjgdmaebadhbocahppod) — prefer an explicit id file.
func extensionID(extDir string) (string, error) {
	// Explicit override: <extDir>/../.extension-id (written once).
	if raw, err := os.ReadFile(filepath.Join(extDir, "..", ".extension-id")); err == nil {
		if id := strings.TrimSpace(string(raw)); id != "" {
			return id, nil
		}
	}
	// manifest "key" -> id hash (store installs).
	raw, err := os.ReadFile(filepath.Join(extDir, "manifest.json"))
	if err != nil {
		return "", err
	}
	var m struct {
		Key  string `json:"key"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", err
	}
	if m.Key != "" {
		sum := sha256.Sum256([]byte(m.Key))
		const alpha = "abcdefghijklmnop"
		var sb strings.Builder
		for _, b := range sum[:16] {
			sb.WriteByte(alpha[b>>4])
			sb.WriteByte(alpha[b&15])
		}
		return sb.String(), nil
	}
	return "", fmt.Errorf("no key in manifest (write id to <extDir>/../.extension-id)")
}

// browserWS returns the browser-level DevTools websocket URL.
func browserWS(ctx context.Context, port int) (string, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("http://127.0.0.1:%d/json/version", port), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return "", err
	}
	var v struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", err
	}
	if v.WebSocketDebuggerURL == "" {
		return "", fmt.Errorf("no browser websocket")
	}
	return v.WebSocketDebuggerURL, nil
}

// SeedExtensionKeyLive writes the solver API key into the ALREADY-RUNNING
// extension's chrome.storage.local by attaching to its SERVICE WORKER
// through the BROWSER websocket and evaluating a storage write in the
// worker's own context (the only path that works: page-scoped attach to
// foreign targets is rejected "Not allowed", per-target page sockets go
// deaf after extension tabs open, but browser-socket worker attach
// succeeds — verified live). Writes defaultConfig:{apiKey} (the shape the
// worker's own loader reads first). Polls up to ~100s for policy/download
// install; returns an error (warn-only for callers) if no worker shows.
func SeedExtensionKeyLive(ctx context.Context, port int, extDir, apiKey string, log func(string, ...any)) error {
	// Extension id comes from the loaded dir's manifest.json (single
	// source of truth — never a component-id blocklist, which silently
	// matches the WRONG worker, e.g. TestRunner's mpmjabmd...).
	extID, err := extensionID(extDir)
	if err != nil {
		return err
	}
	setExpr := fmt.Sprintf(`chrome.storage.local.set({defaultConfig:{apiKey:%q}}).then(()=>'seeded')`, apiKey)
	getExpr := `chrome.storage.local.get('defaultConfig').then(r=>JSON.stringify(r).slice(0,120))`
	deadline := time.Now().Add(100 * time.Second)
	for time.Now().Before(deadline) {
		targets, err := cdp.ListTargets(ctx, port)
		if err != nil {
			return err
		}
		var workerID string
		for _, t := range targets {
			if t.Type == "service_worker" && strings.Contains(t.URL, extID) {
				workerID = t.ID
				break
			}
		}
		if workerID != "" {
			if err := seedWorkerStorage2(ctx, port, workerID, setExpr, getExpr); err == nil {
				log("extension key seeded live")
				return nil
			} else if ctx.Err() != nil {
				return ctx.Err()
			}
			// Transient attach failure (worker restarting after
			// policy install): keep polling, don't fail the run.
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	return fmt.Errorf("extension worker never appeared (dir %s)", extDir)
}

// seedWorkerStorage2 attaches to the worker through the BROWSER socket
// (the only attach path workers accept) and runs the set/get pair.
func seedWorkerStorage2(ctx context.Context, port int, workerID, setExpr, getExpr string) error {
	bws, err := browserWS(ctx, port)
	if err != nil {
		return err
	}
	client, err := cdp.Dial(ctx, bws)
	if err != nil {
		return err
	}
	defer client.Close()
	raw, err := client.Call(ctx, "Target.attachToTarget", map[string]any{
		"targetId": workerID, "flatten": true,
	}, "")
	if err != nil {
		return err
	}
	var att struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &att); err != nil {
		return err
	}
	sess := &cdp.Session{C: client, ID: att.SessionID}
	// Raw calls: Session.Evaluate throws on worker sessions even for
	// valid expressions (verified live); read result.value directly.
	evalRaw := func(expr string) (string, error) {
		r2, err := sess.Call(ctx, "Runtime.evaluate", map[string]any{
			"expression": expr, "awaitPromise": true,
		})
		if err != nil {
			return "", err
		}
		var res struct {
			Result struct {
				Value string `json:"value"`
			} `json:"result"`
			ExceptionDetails *struct {
				Text string `json:"text"`
			} `json:"exceptionDetails"`
		}
		if err := json.Unmarshal(r2, &res); err != nil {
			return "", err
		}
		if res.ExceptionDetails != nil {
			return "", fmt.Errorf("js exception: %s", res.ExceptionDetails.Text)
		}
		return res.Result.Value, nil
	}
	if v, err := evalRaw(setExpr); err != nil {
		return fmt.Errorf("seed write: %w", err)
	} else if v != "seeded" {
		return fmt.Errorf("unexpected seed result: %q", v)
	}
	v, err := evalRaw(getExpr)
	if err != nil {
		return fmt.Errorf("seed readback: %w", err)
	}
	if !strings.Contains(v, "apiKey") {
		return fmt.Errorf("key not persisted: %s", v)
	}
	return nil
}

// seedPopupStorage opens the extension popup page in a fresh tab (it is a
// same-origin chrome-extension:// target, so chrome.storage is writable
// from its own context), evaluates the set/get expressions inside that
// tab's session, and closes the tab. Attaching follows the probe pattern:
// dial the TARGET's own websocket, then attach — never the browser socket
// (foreign targets are rejected with "Not allowed" there).
func seedPopupStorage(ctx context.Context, port int, targets []cdp.Target, tabURL, setExpr, getExpr string) error {
	tab, err := cdp.NewTab(ctx, port, tabURL)
	if err != nil {
		return err
	}
	closeTab := func() {
		req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("http://127.0.0.1:%d/json/close/%s", port, tab.ID), nil)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
		}
	}
	defer closeTab()
	deadline := time.Now().Add(30 * time.Second)
	var ws string
	for time.Now().Before(deadline) {
		cur, err := cdp.ListTargets(ctx, port)
		if err != nil {
			return err
		}
		for _, t := range cur {
			if t.ID == tab.ID {
				ws = t.WebSocketDebuggerURL
			}
		}
		if ws != "" {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	if ws == "" {
		return fmt.Errorf("popup tab never listed")
	}
	client, err := cdp.Dial(ctx, ws)
	if err != nil {
		return err
	}
	defer client.Close()
	sess, err := cdp.AttachTo(ctx, client, tab.ID)
	if err != nil {
		return err
	}
	if _, err := sess.Evaluate(ctx, setExpr); err != nil {
		return fmt.Errorf("seed write: %w", err)
	}
	v, err := sess.Evaluate(ctx, getExpr)
	if err != nil {
		return fmt.Errorf("seed readback: %w", err)
	}
	s, _ := v.(string)
	if !strings.Contains(s, "apiKey") {
		return fmt.Errorf("key not persisted: %s", s)
	}
	return nil
}

// seedWorkerStorage dials the BROWSER websocket (from /json/version),
// attaches to the worker target through it, and sets config.apiKey in
// its chrome.storage.local. (Attaching via a page-scoped session is
// rejected with "Not allowed" for foreign targets; dialing the worker's
// own target websocket also fails — only the browser session owns all
// targets.)
func seedWorkerStorage(ctx context.Context, port int, targetID, apiKey string) error {
	bws, err := browserWS(ctx, port)
	if err != nil {
		return err
	}
	client, err := cdp.Dial(ctx, bws)
	if err != nil {
		return err
	}
	defer client.Close()
	raw, err := client.Call(ctx, "Target.attachToTarget", map[string]any{
		"targetId": targetID, "flatten": true,
	}, "")
	if err != nil {
		return err
	}
	var att struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &att); err != nil {
		return err
	}
	sess := &cdp.Session{C: client, ID: att.SessionID}
	for _, m := range []string{"Runtime.enable"} {
		if _, err := sess.Call(ctx, m, nil); err != nil {
			return fmt.Errorf("%s: %w", m, err)
		}
	}
	// NOTE: plain Evaluate (returnByValue+awaitPromise) throws "js
	// exception" on service-worker sessions even for valid expressions
	// (verified live). Use the raw call and read result.value directly.
	expr := fmt.Sprintf(`chrome.storage.local.set({config:{apiKey:%q}}).then(()=>'seeded')`, apiKey)
	raw2, err := sess.Call(ctx, "Runtime.evaluate", map[string]any{
		"expression": expr, "awaitPromise": true,
	})
	if err != nil {
		return err
	}
	var res struct {
		Result struct {
			Type  string `json:"type"`
			Value string `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw2, &res); err != nil {
		return err
	}
	if res.ExceptionDetails != nil {
		return fmt.Errorf("js exception: %s", res.ExceptionDetails.Text)
	}
	if res.Result.Value != "seeded" {
		return fmt.Errorf("unexpected seed result: %q", res.Result.Value)
	}
	// Read back to confirm persistence (not just call success).
	raw2, err = sess.Call(ctx, "Runtime.evaluate", map[string]any{
		"expression": `chrome.storage.local.get('config').then(r=>JSON.stringify(r).slice(0,60))`,
		"awaitPromise": true,
	})
	if err != nil {
		return err
	}
	var res2 struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw2, &res2); err != nil {
		return err
	}
	if !strings.Contains(res2.Result.Value, apiKey[:12]) {
		return fmt.Errorf("key not persisted: %s", res2.Result.Value)
	}
	return nil
}

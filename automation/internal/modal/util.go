package modal

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/uchabokeria/autokey/automation/internal/cdp"
)

// ---------- DOM micro-tools ----------

func selVisible(ctx context.Context, s *cdp.Session, sel string) bool {
	v, err := s.Evaluate(ctx, fmt.Sprintf(
		`(function(){var e=document.querySelector(%q);return !!e&&!!e.offsetParent;})()`, sel))
	if err != nil {
		return false
	}
	b, _ := v.(bool)
	return b
}

func docText(s *cdp.Session) (string, error) {
	v, err := s.Evaluate(context.Background(),
		`document.body?document.body.innerText.slice(0,6000):''`)
	if err != nil {
		return "", err
	}
	str, _ := v.(string)
	return str, nil
}

func waitAnyText(ctx context.Context, s *cdp.Session, timeout time.Duration, needles ...string) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, n := range needles {
			if ok, _ := uiHas(s, n); ok {
				return nil
			}
		}
		time.Sleep(800 * time.Millisecond)
	}
	return fmt.Errorf("none of %q appeared in time", needles)
}

func uiHas(s *cdp.Session, needle string) (bool, error) {
	txt, err := docText(s)
	return strings.Contains(strings.ToLower(txt), strings.ToLower(needle)), err
}

func closeDialog(ctx context.Context, s *cdp.Session) error {
	_, err := s.Evaluate(ctx, `(function(){
	  var b=document.querySelector('[aria-label=Close]');
	  if(b){b.click();return true;}
	  document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true}));
	  return false;})()`)
	return err
}

// typeInto sends REAL key events into a CSS-selected field (React-safe:
// no programmatic value sets). Focus+select-all+delete happens first —
// trusted typing APPENDS otherwise, silently doubling values (verified:
// doubled password → "Wrong password" loop).
func typeInto(ctx context.Context, s *cdp.Session, sel, val string) error {
	v, err := s.Evaluate(ctx, fmt.Sprintf(
		`(function(){var e=document.querySelector(%q);if(!e)return false;e.focus();e.select();return true;})()`, sel))
	if err != nil {
		return err
	}
	if b, _ := v.(bool); !b {
		return fmt.Errorf("no element matches %s", sel)
	}
	if err := s.PressKey(ctx, "Delete"); err != nil {
		return err
	}
	// Verify the field is actually empty; JS-clear fallback when Delete
	// missed (some renders ignore trusted delete on unbound inputs).
	v, err = s.Evaluate(ctx, fmt.Sprintf(
		`(function(){var e=document.querySelector(%q); if(e.value==='')return true;
		  var d=Object.getOwnPropertyDescriptor(Object.getPrototypeOf(e),'value'); d.set.call(e,'');
		  e.dispatchEvent(new Event('input',{bubbles:true})); return e.value==='';})()`, sel))
	if err != nil {
		return err
	}
	if b, _ := v.(bool); !b {
		return fmt.Errorf("could not clear %s", sel)
	}
	return typeKeys(ctx, s, val)
}

func typeIntoFocusedOrSelector(ctx context.Context, s *cdp.Session, sel, val string) error {
	v, err := s.Evaluate(ctx, fmt.Sprintf(
		`(function(){var e=document.activeElement&&document.activeElement.tagName==='INPUT'?document.activeElement:null;
		  if(!e){var c=document.querySelectorAll(%q);if(!c.length)return false;e=c[c.length-1];}
		  e.focus();e.select();return true;})()`, sel))
	if err != nil {
		return err
	}
	if b, _ := v.(bool); !b {
		return fmt.Errorf("no focusable input (%s)", sel)
	}
	if err := s.PressKey(ctx, "Delete"); err != nil {
		return err
	}
	return typeKeys(ctx, s, val)
}

func typeKeys(ctx context.Context, s *cdp.Session, val string) error {
	for _, r := range val {
		if err := s.KeyPress(ctx, r); err != nil {
			return err
		}
		time.Sleep(60 * time.Millisecond)
	}
	return nil
}

func urlEscape(s string) string { return url.QueryEscape(s) }

func mask(v string) string {
	if len(v) <= 6 {
		return v
	}
	return v[:6] + "…"
}

// ---------- Stripe element iframes ----------
//
// Stripe renders card fields inside cross-origin element iframes. Like
// the Meta billing OOPIFs, each resolves via /json/list (type=iframe,
// js.stripe.com URL) and is driven on ITS OWN target socket.

type stripeFrame struct {
	title string
	url   string
	ws    string
}

func stripeFrames(ctx context.Context, port int) ([]stripeFrame, error) {
	targets, err := cdp.ListTargets(ctx, port)
	if err != nil {
		return nil, err
	}
	var out []stripeFrame
	for _, t := range targets {
		if t.Type != "iframe" || !strings.Contains(t.URL, "js.stripe.com") {
			continue
		}
		out = append(out, stripeFrame{url: t.URL, ws: t.WebSocketDebuggerURL, title: frameHint(t.URL)})
	}
	return out, nil
}

func frameHint(u string) string {
	for _, k := range []string{"cardNumber", "cardExpiry", "cardCvc"} {
		if strings.Contains(u, k) {
			return k
		}
	}
	return u
}

// typeInStripeFrame focuses the frame's single input and inserts text
// keystroke-wise (Stripe ignores programmatic value sets entirely).
func typeInStripeFrame(ctx context.Context, ws, val string) error {
	dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	client, err := cdp.Dial(dctx, ws)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()

	raw, err := client.Call(dctx, "Runtime.evaluate", map[string]any{
		"expression":    `(function(){var i=document.querySelector('input');if(!i)return false;i.focus();return true;})()`,
		"returnByValue": true,
	}, "")
	if err != nil {
		return err
	}
	var r struct {
		Result struct {
			Value bool `json:"value"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return err
	}
	if !r.Result.Value {
		return fmt.Errorf("no focusable stripe input in frame")
	}
	for _, chr := range val {
		if _, err := client.Call(dctx, "Input.insertText", map[string]any{"text": string(chr)}, ""); err != nil {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil
}

func parseBool(raw []byte, dst any) error { return json.Unmarshal(raw, dst) }

// ---------- modal CLI orchestration ----------
//
// `modal setup` / `modal token new` print the token-flow URL when the
// browser can't be launched (BROWSER=/bin/false). The process STAYS
// ALIVE waiting for the web authorization to complete, so: capture the
// URL, authorize in OUR tab, then wait for process exit.

func runModalUntilURL(ctx context.Context, args []string) (string, func() error, error) {
	cmd := exec.CommandContext(ctx, "modal", args...)
	cmd.Env = append(os.Environ(), "BROWSER=/bin/false")
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Start(); err != nil {
		return "", nil, err
	}
	wait := cmd.Wait
	urlCh := make(chan string, 1)
	re := regexp.MustCompile(`https://modal\.com/token-flow/tf-\S+`)
	go func() {
		sc := bufio.NewScanner(&out)
		sc.Buffer(make([]byte, 64*1024), 1<<20)
		for sc.Scan() {
			if m := re.FindString(sc.Text()); m != "" {
				select {
				case urlCh <- m:
				default:
				}
			}
		}
	}()
	select {
	case u := <-urlCh:
		return u, wait, nil
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		return "", nil, fmt.Errorf("no token-flow URL within 30s (out=%.200s err=%.200s)",
			out.String(), errb.String())
	}
}

// ---------- ~/.modal.toml ----------

type tomlProfile struct {
	tokenID     string
	tokenSecret string
}

func readTomlProfiles() map[string]tomlProfile {
	out := map[string]tomlProfile{}
	fh, err := os.Open(os.ExpandEnv("~/.modal.toml"))
	if err != nil {
		return out
	}
	defer fh.Close()
	cur := ""
	sc := bufio.NewScanner(fh)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			cur = strings.Trim(line, "[]")
			continue
		}
		if cur == "" {
			continue
		}
		p := out[cur]
		if v, ok := strings.CutPrefix(line, "token_id"); ok {
			p.tokenID = trimQuote(v)
		}
		if v, ok := strings.CutPrefix(line, "token_secret"); ok {
			p.tokenSecret = trimQuote(v)
		}
		out[cur] = p
	}
	return out
}

func trimQuote(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "=")
	return strings.Trim(strings.TrimSpace(s), `"`)
}

func diffToml(before, after map[string]tomlProfile) (ws, id, sec string) {
	for name, p := range after {
		old, existed := before[name]
		if !existed || old.tokenID != p.tokenID || old.tokenSecret != p.tokenSecret {
			return name, p.tokenID, p.tokenSecret
		}
	}
	return "", "", ""
}

var (
	lastWKReg = regexp.MustCompile(`wk-[A-Za-z0-9]+`)
	lastWSReg = regexp.MustCompile(`ws-[A-Za-z0-9]+`)
)

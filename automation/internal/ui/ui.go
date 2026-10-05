// Package ui drives pages purely by visible text. Every finder matches on
// normalized textContent (exact or substring); no caller may depend on tag
// names, ids, or CSS classes, because those change. Coordinates come from
// getBoundingClientRect after scrollIntoView, and all input goes through
// trusted CDP keyboard/mouse events - never programmatic value sets.
package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"time"

	"github.com/uchabokeria/autokey/automation/internal/cdp"
)

// ---------------------------------------------------------------- timing

// Pause sleeps a jittered 300-900ms between steps.
func Pause() { time.Sleep(time.Duration(300+rand.Intn(600)) * time.Millisecond) }

// TypeDelay sleeps a jittered 80-250ms between keystrokes.
func TypeDelay() { time.Sleep(time.Duration(80+rand.Intn(170)) * time.Millisecond) }

// ------------------------------------------------------------ page state

// Text returns normalized body innerText (truncated for logs).
func Text(ctx context.Context, s *cdp.Session, n int) (string, error) {
	t, err := s.EvalString(ctx, `document.body?document.body.innerText.replace(/\s+/g,' '):''`)
	if err != nil {
		return "", err
	}
	if len(t) > n {
		t = t[:n]
	}
	return t, nil
}

// Location returns the current URL.
func Location(ctx context.Context, s *cdp.Session) (string, error) {
	return s.EvalString(ctx, "location.href")
}

// WaitText polls until any needle appears in body text (or timeout).
func WaitText(ctx context.Context, s *cdp.Session, timeout time.Duration, needles ...string) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		t, err := Text(ctx, s, 4000)
		if err == nil {
			for _, n := range needles {
				if strings.Contains(t, n) {
					return nil
				}
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	t, _ := Text(ctx, s, 200)
	return fmt.Errorf("timeout waiting for %q (at %.120s)", needles, t)
}

// CaptchaCheck implements the CAPTCHA policy: detect -> screenshot ->
// abort, never solve. Returns a *BlockedError on detection.
func CaptchaCheck(ctx context.Context, s *cdp.Session, shotPath string) error {
	t, err := Text(ctx, s, 3000)
	if err != nil {
		return err
	}
	low := strings.ToLower(t)
	for _, sig := range []string{"captcha", "recaptcha", "verify you are human", "unusual traffic", "access denied", "403 forbidden"} {
		if strings.Contains(low, sig) {
			_ = s.Screenshot(ctx, shotPath)
			return &BlockedError{Reason: "blocked-captcha", Detail: sig, Shot: shotPath}
		}
	}
	return nil
}

// BlockedError aborts the run for ToS/fingerprint reasons.
type BlockedError struct {
	Reason, Detail, Shot string
}

func (e *BlockedError) Error() string {
	return fmt.Sprintf("aborted: %s (%s), screenshot at %s - surface in dashboard, never solve", e.Reason, e.Detail, e.Shot)
}

// ------------------------------------------------------------- finders

// finderJS locates the first VISIBLE element whose normalized text matches.
// kinds: button-like (default), link, input, any. mode: exact|contains.
const finderJS = `(function(label, kinds, mode){
  function norm(t){return (t||'').replace(/\s+/g,' ').trim()}
  function visible(e){var r=e.getBoundingClientRect();return r.width>2&&r.height>2}
  var tags = kinds==='link' ? ['A'] :
             kinds==='input' ? ['INPUT','TEXTAREA','SELECT'] :
             kinds==='any' ? ['BUTTON','A','INPUT','TEXTAREA','SELECT','DIV','SPAN'] :
             ['BUTTON','A'];
  if(kinds==='button'){
    var extra=Array.prototype.slice.call(document.querySelectorAll('div[role=button],[role=button]'));
    var base=Array.prototype.slice.call(document.querySelectorAll(tags.join(',')));
    var els=base.concat(extra);
  } else {
    var els=Array.prototype.slice.call(document.querySelectorAll(tags.join(',')));
  }
  var want=norm(label).toLowerCase();
  for(var i=0;i<els.length;i++){
    var t=norm(els[i].innerText||els[i].value||'').toLowerCase();
    var hit = mode==='exact' ? (t===want) : (t.indexOf(want)>=0);
    if(hit&&visible(els[i]))return true;
  }
  return false;
})(%s,%s,%s)`

const locateJS = `(function(label, kinds, mode){
  function norm(t){return (t||'').replace(/\s+/g,' ').trim()}
  function visible(e){var r=e.getBoundingClientRect();return r.width>2&&r.height>2}
  var tags = kinds==='link' ? ['A'] :
             kinds==='input' ? ['INPUT','TEXTAREA','SELECT'] :
             kinds==='any' ? ['BUTTON','A','INPUT','TEXTAREA','SELECT','DIV','SPAN'] :
             ['BUTTON','A'];
  var els;
  if(kinds==='button'){
    var extra=Array.prototype.slice.call(document.querySelectorAll('div[role=button],[role=button]'));
    els=Array.prototype.slice.call(document.querySelectorAll(tags.join(','))).concat(extra);
  } else {
    els=Array.prototype.slice.call(document.querySelectorAll(tags.join(',')));
  }
  var want=norm(label).toLowerCase();
  for(var i=0;i<els.length;i++){
    var t=norm(els[i].innerText||els[i].value||'').toLowerCase();
    var hit = mode==='exact' ? (t===want) : (t.indexOf(want)>=0);
    if(hit&&visible(els[i])){
      els[i].scrollIntoView({block:'center'});
      var r=els[i].getBoundingClientRect();
      return [Math.round(r.x+r.width/2),Math.round(r.y+r.height/2)];
    }
  }
  return null;
})(%s,%s,%s)`

func q(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// HasText reports whether visible text matching label exists. Pure
// textContent check via body.innerText: tag-independent on purpose, so
// headings, labels, and spans all count (kinds/mode kept for signature
// parity with CoordsFor; mode "exact" still needs a clickable match,
// which CoordsFor resolves).
func HasText(ctx context.Context, s *cdp.Session, label, kinds, mode string) (bool, error) {
	t, err := Text(ctx, s, 4000)
	if err != nil {
		return false, err
	}
	if mode == "exact" {
		// exact needs a clickable element, not just screen text
		v, err := s.Evaluate(ctx, fmt.Sprintf(finderJS, q(label), q(kinds), q(mode)))
		if err != nil {
			return false, err
		}
		b, _ := v.(bool)
		return b, nil
	}
	return strings.Contains(strings.ToLower(t), strings.ToLower(strings.Join(strings.Fields(label), " "))), nil
}

// CoordsFor scrolls the first visible match into view and returns its
// viewport center, or an error when nothing matches.
func CoordsFor(ctx context.Context, s *cdp.Session, label, kinds, mode string) (int, int, error) {
	v, err := s.Evaluate(ctx, fmt.Sprintf(locateJS, q(label), q(kinds), q(mode)))
	if err != nil {
		return 0, 0, err
	}
	arr, ok := v.([]any)
	if !ok || len(arr) < 2 {
		t, _ := Text(ctx, s, 160)
		return 0, 0, fmt.Errorf("no visible %s %q (at %.160s)", kinds, label, t)
	}
	return int(arr[0].(float64)), int(arr[1].(float64)), nil
}

// ClickText finds by text, moves the mouse, and clicks.
func ClickText(ctx context.Context, s *cdp.Session, label, kinds, mode string) error {
	x, y, err := CoordsFor(ctx, s, label, kinds, mode)
	if err != nil {
		return err
	}
	Pause()
	return s.Click(ctx, x, y)
}

// ClickAdvance clicks label and waits until any of want appears, retrying
// the click (with a fresh query each time, since Comet re-renders shift
// coordinates) up to tries times.
func ClickAdvance(ctx context.Context, s *cdp.Session, label, kinds, mode string, wait time.Duration, tries int, want ...string) error {
	var last error
	for i := 0; i < tries; i++ {
		if err := ClickText(ctx, s, label, kinds, mode); err != nil {
			last = err
			time.Sleep(2 * time.Second)
			continue
		}
		if err := WaitText(ctx, s, wait, want...); err == nil {
			return nil
		} else {
			last = err
		}
	}
	t, _ := Text(ctx, s, 160)
	return fmt.Errorf("click %q did not reach %q after %d tries (last: %v; at %.160s)", label, want, tries, last, t)
}

// Dialog helpers: the app renders native <dialog> elements (create form,
// created result, rename, delete, identity-confirm...). Exactly one is
// open at a time, so `dialog[open]` is the scope - structural, no role or
// title guessing. Text matching still picks the button/input INSIDE it,
// per the textContent-first rule.
const dlgScopeJS = `document.querySelector('dialog[open]')`

// CoordsInDialog finds a text match inside the open dialog.
func CoordsInDialog(ctx context.Context, s *cdp.Session, label, mode string) (int, int, error) {
	v, err := s.Evaluate(ctx, fmt.Sprintf(`(function(){
	  function norm(t){return (t||'').replace(/\s+/g,' ').trim()}
	  var scope=document.querySelector('dialog[open]');
	  if(!scope)return null;
	  var want=norm(%s).toLowerCase();
	  var hits=[];
	  Array.from(scope.querySelectorAll('button,a,div[role=button],input')).forEach(function(e){
	    var t=norm(e.innerText||e.value||'').toLowerCase();
	    var hit = %s==='exact' ? (t===want) : (t.indexOf(want)>=0);
	    var r=e.getBoundingClientRect();
	    if(hit&&r.width>2&&r.height>2)hits.push(e);
	  });
	  if(!hits.length)return null;
	  var el=hits[hits.length-1];
	  el.scrollIntoView({block:'center'});
	  var r=el.getBoundingClientRect();
	  return [Math.round(r.x+r.width/2),Math.round(r.y+r.height/2)];
	})()`, q(label), q(mode)))
	if err != nil {
		return 0, 0, err
	}
	arr, ok := v.([]any)
	if !ok || len(arr) < 2 {
		return 0, 0, fmt.Errorf("no dialog match %q", label)
	}
	return int(arr[0].(float64)), int(arr[1].(float64)), nil
}

// ClickDialog clicks a text match inside the open dialog.
func ClickDialog(ctx context.Context, s *cdp.Session, label, mode string) error {
	x, y, err := CoordsInDialog(ctx, s, label, mode)
	if err != nil {
		return err
	}
	Pause()
	return s.Click(ctx, x, y)
}

// ClickAdvanceDialog clicks inside the dialog and waits for want,
// retrying with fresh coords like ClickAdvance.
func ClickAdvanceDialog(ctx context.Context, s *cdp.Session, label, mode string, wait time.Duration, tries int, want ...string) error {
	var last error
	for i := 0; i < tries; i++ {
		if err := ClickDialog(ctx, s, label, mode); err != nil {
			last = err
			time.Sleep(2 * time.Second)
			continue
		}
		if err := WaitDialogText(ctx, s, wait, want...); err == nil {
			return nil
		} else {
			last = err
		}
	}
	t, _ := Text(ctx, s, 160)
	return fmt.Errorf("dialog click %q did not reach %q after %d tries (last: %v; at %.160s)", label, want, tries, last, t)
}

// WaitDialogText polls the OPEN dialog's text (not body text: hidden
// pre-rendered dialogs pollute body.innerText with template copy like
// "New API key created", causing false-positive matches).
func WaitDialogText(ctx context.Context, s *cdp.Session, timeout time.Duration, needles ...string) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		t, err := s.EvalString(ctx, `(function(){
		  var d=document.querySelector('dialog[open]');
		  return d?(d.innerText||'').replace(/\s+/g,' '):'';
		})()`)
		if err == nil {
			for _, n := range needles {
				if strings.Contains(t, n) {
					return nil
				}
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("timeout waiting in dialog for %q", needles)
}

// TypeInDialog types into the first text input inside the open dialog,
// retrying briefly while React mounts the input.
func TypeInDialog(ctx context.Context, s *cdp.Session, text string) error {
	var last error
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		v, err := s.Evaluate(ctx, `(function(){
	  var scope=document.querySelector('dialog[open]');
	  if(!scope)return null;
	  var ins=Array.from(scope.querySelectorAll('input')).filter(function(e){
	    var t=(e.type||'text').toLowerCase();
	    if(t==='checkbox'||t==='radio'||t==='hidden'||t==='submit'||t==='button'||t==='file')return false;
	    var r=e.getBoundingClientRect();return r.width>2&&r.height>2;
	  });
	  if(!ins.length)return null;
	  ins[0].scrollIntoView({block:'center'});
	  var r=ins[0].getBoundingClientRect();
	  return [Math.round(r.x+r.width/2),Math.round(r.y+r.height/2)];
	})()`)
		if err == nil {
			if arr, ok := v.([]any); ok && len(arr) >= 2 {
				return clickType(ctx, s, int(arr[0].(float64)), int(arr[1].(float64)), text)
			}
			last = fmt.Errorf("no dialog input found")
		} else {
			last = err
		}
		time.Sleep(1500 * time.Millisecond)
	}
	return last
}

// TypeText focuses the element found by label and types via trusted
// keyboard events with human jitter. label may be placeholder-adjacent
// text; when focusLabel is empty, types into document.activeElement.
func TypeText(ctx context.Context, s *cdp.Session, focusLabel, text string) error {
	if focusLabel != "" {
		x, y, err := CoordsFor(ctx, s, focusLabel, "input", "contains")
		if err != nil {
			// fall back: first visible text input
			x, y, err = CoordsFor(ctx, s, "", "input", "contains")
			if err != nil {
				return err
			}
		}
		if err := s.Click(ctx, x, y); err != nil {
			return err
		}
		time.Sleep(400 * time.Millisecond)
	}
	for _, ch := range text {
		if err := s.KeyPress(ctx, ch); err != nil {
			return err
		}
		TypeDelay()
	}
	return nil
}

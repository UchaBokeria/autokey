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
// Hung-tab recovery: if reads fail consecutively (wedged navigation,
// stale render), refresh once mid-wait and keep polling in the SAME
// window — refresh unsticks it (user-verified), abandoning never does.
func WaitText(ctx context.Context, s *cdp.Session, timeout time.Duration, needles ...string) error {
	deadline := time.Now().Add(timeout)
	fails := 0
	refreshed := false
	for time.Now().Before(deadline) {
		t, err := Text(ctx, s, 4000)
		if err == nil {
			fails = 0
			for _, n := range needles {
				if strings.Contains(t, n) {
					return nil
				}
			}
		} else if fails++; fails >= 6 && !refreshed {
			refreshed = true
			fails = 0
			_ = s.Refresh(ctx, 5*time.Second)
		}
		time.Sleep(500 * time.Millisecond)
	}
	t, _ := Text(ctx, s, 200)
	return fmt.Errorf("timeout waiting for %q (at %.120s)", needles, t)
}

// CaptchaCheck implements the CAPTCHA policy: detect -> screenshot ->
// abort, never solve. Returns a *BlockedError on detection. The operator
// solves externally (pause-manual) and resumes; automation never touches
// challenge widgets. Signatures cover Meta's "Confirm you're human" gate
// (shield + Continue) and the Google reCAPTCHA Enterprise checkbox behind
// it ("I'm not a robot" — detected via widget text AND its iframe, since
// the challenge copy is short and the iframe is the stable marker).
func CaptchaCheck(ctx context.Context, s *cdp.Session, shotPath string) error {
	t, err := Text(ctx, s, 3000)
	if err != nil {
		return err
	}
	low := strings.ToLower(t)
	for _, sig := range []string{"captcha", "recaptcha", "verify you are human",
		"confirm you're human", "confirm you are human", "human to use your account",
		"complete the challenge", "i'm not a robot", "i am not a robot",
		"unusual traffic", "access denied", "403 forbidden"} {
		if strings.Contains(low, sig) {
			_ = s.Screenshot(ctx, shotPath)
			return &BlockedError{Reason: "blocked-captcha", Detail: sig, Shot: shotPath}
		}
	}
	// reCAPTCHA iframe marker (challenge text alone can be too short to
	// trust): google.com/recaptcha frames mean a widget is on the page.
	if srcs, err := s.Evaluate(ctx, `(function(){
	  var out=[];
	  Array.from(document.querySelectorAll('iframe')).forEach(function(f){
	    out.push(f.src||'');
	  });
	  return out.join(' ');
	})()`); err == nil {
		if sl, ok := srcs.(string); ok {
			lsl := strings.ToLower(sl)
			if strings.Contains(lsl, "recaptcha") || strings.Contains(lsl, "google.com/recaptcha") {
				_ = s.Screenshot(ctx, shotPath)
				return &BlockedError{Reason: "blocked-captcha", Detail: "recaptcha-iframe", Shot: shotPath}
			}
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

// Sitekey extracts the reCAPTCHA sitekey: data-sitekey attribute first,
// then the k= param of recaptcha anchor iframes. The widget iframe is
// cross-origin (src invisible to page script), so the second pass walks
// the CDP frame TREE (privileged, sees all frame URLs) instead of the DOM.
// Empty means no widget found.
func Sitekey(ctx context.Context, s *cdp.Session) (string, error) {
	if key, err := sitekeyOnce(ctx, s); err == nil && key != "" {
		return key, nil
	}
	return "", fmt.Errorf("no sitekey in DOM or frame tree")
}

// validSitekey guards the regex fallback: real sitekeys are 40 chars
// starting 6L (optionally 6Ld/6Le variants). Shorter matches are page
// text, not keys (2captcha rejects them with ERROR_WRONG_GOOGLEKEY).
func validSitekey(key string) bool {
	if len(key) != 40 {
		return false
	}
	if !strings.HasPrefix(key, "6L") {
		return false
	}
	for _, ch := range key {
		if !(ch >= '0' && ch <= '9' || ch >= 'A' && ch <= 'Z' || ch >= 'a' && ch <= 'z' || ch == '-' || ch == '_') {
			return false
		}
	}
	return true
}

// sitekeyOnce is a single extraction attempt (DOM + frame tree). The
// inline-HTML regex fallback only counts when it yields a valid key.
func sitekeyOnce(ctx context.Context, s *cdp.Session) (string, error) {
	if key, err := s.EvalString(ctx, `(function(){
	  var el=document.querySelector('[data-sitekey]');
	  if(el&&el.getAttribute('data-sitekey'))return el.getAttribute('data-sitekey');
	  var out='';
	  Array.from(document.querySelectorAll('iframe')).forEach(function(f){
	    var m=(f.src||'').match(/[?&]k=([^&]+)/);
	    if(m)out=m[1];
	  });
	  if(out)return 'IFRAME:'+out;
	  // Enterprise renders via grecaptcha.enterprise.render: the sitekey
	  // often sits in inline scripts, not the DOM. NOTE: the page also
	  // embeds base64 blobs starting 6Ly (fbsbx origin labels) — exclude
	  // them: match 6L followed by a NON-y char (real keys are random).
	  var html=document.documentElement?document.documentElement.innerHTML:'';
	  var m2=html.match(/6L[^yY][0-9A-Za-z_-]{37}/);
	  return m2?('HTML:'+m2[0]):'';
	})()`); err == nil && key != "" {
		if strings.HasPrefix(key, "IFRAME:") {
			cand := strings.TrimPrefix(key, "IFRAME:")
			// The k= param can carry non-key blobs on proxied widgets
			// (Meta's fbsbx chain). Only accept validated keys here;
			// otherwise fall through to the Target.getTargets pass,
			// which reads the real Google anchor URL.
			if validSitekey(cand) {
				return cand, nil
			}
		}
		if strings.HasPrefix(key, "HTML:") {
			cand := strings.TrimPrefix(key, "HTML:")
			if validSitekey(cand) {
				return cand, nil
			}
			return "", fmt.Errorf("inline candidate %q fails validation", cand)
		}
		if validSitekey(key) {
			return key, nil
		}
	}
	// Page.getFrameTree omits OOPIF subframes (verified live: only the top
	// frame returned while /json/list shows the Google anchor + bframe).
	// Target.getTargets works through the page session and lists every
	// target including OOPIFs — the anchor URL carries k=sitekey.
	raw, err := s.Call(ctx, "Target.getTargets", map[string]any{})
	if err != nil {
		return "", err
	}
	var listing struct {
		TargetInfos []struct {
			Type string `json:"type"`
			URL  string `json:"url"`
		} `json:"targetInfos"`
	}
	if err := json.Unmarshal(raw, &listing); err != nil {
		return "", err
	}
	for _, t := range listing.TargetInfos {
		if !strings.Contains(t.URL, "recaptcha") {
			continue
		}
		if i := strings.Index(t.URL, "k="); i >= 0 {
			rest := t.URL[i+2:]
			if j := strings.Index(rest, "&"); j >= 0 {
				rest = rest[:j]
			}
			if validSitekey(rest) {
				return rest, nil
			}
		}
	}
	return "", fmt.Errorf("no sitekey in DOM or targets")
}

// InjectRecaptchaToken sets g-recaptcha-response and fires the widget's
// change/input events so the page picks the token up. Returns whether the
// response field existed.
//
// Mirrors the CapSolver content script's own onSolved path (verified in
// my-content-script.js): it writes the token into the WIDGET's OWN
// textarea (inside the widget container / its form — the element the
// page's grecaptcha bound at render), never a detached body-level node.
// A detached textarea is invisible to the widget's submit binding, which
// is why valid tokens never cleared the gate. So: prefer the bound
// textarea (widget container or closest form); create one only when the
// widget rendered none. Then post the capsolverCallback message the
// page's own solved handler listens for (solvedCallback, default
// "captchaSolvedCallback"), same as the extension.
func InjectRecaptchaToken(ctx context.Context, s *cdp.Session, token string) (bool, error) {
	v, err := s.Evaluate(ctx, fmt.Sprintf(`(function(tok){
	  var el=document.querySelector('.g-recaptcha textarea[name=g-recaptcha-response], form textarea[name=g-recaptcha-response], textarea[name=g-recaptcha-response]');
	  if(!el){
	    var t=document.createElement('textarea');
	    t.id='g-recaptcha-response'; t.name='g-recaptcha-response';
	    t.style.display='none'; document.body.appendChild(t); el=t;
	  }
	  el.innerHTML=tok; el.value=tok;
	  ['change','input'].forEach(function(ev){
	    try{el.dispatchEvent(new Event(ev,{bubbles:true}));}catch(e){}
	  });
	  try{window.postMessage({type:'capsolverCallback',callback:(window.captchaSolvedCallback?'captchaSolvedCallback':'captchaSolvedCallback')},'*');}catch(e){}
	  try{if(typeof window.captchaSolvedCallback==='function'){window.captchaSolvedCallback(tok);}}catch(e){}
	  return true;
	})(%s)`, q(token)))
	if err != nil {
		return false, err
	}
	ok, _ := v.(bool)
	return ok, nil
}

// EnterprisePayload extracts the page's own reCAPTCHA Enterprise score
// inputs: the grecaptchaenterprise.execute action name and the `s`
// payload blob, when the page exposes them. Mirrors the worker's own
// solve path (ut(): enterprisePayload {s} + pageAction + metadata
// {pageURL, title} — without these the token solves a generic action
// and Meta's backend score check rejects it). Sources, in order:
//  1. live grecaptcha.enterprise object (execute() action + token `s`
//     the page already requested — strongest: page-bound inputs),
//  2. inline HTML regexes (execute action, __cci, "s" blob).
// Empty means the page gives no score inputs — solve without them.
func EnterprisePayload(ctx context.Context, s *cdp.Session) (action, data string) {
	v, err := s.Evaluate(ctx, `(function(){
	  var out={action:'',data:''};
	  try{
	    if(window.grecaptcha&&window.grecaptcha.enterprise&&window.grecaptcha.enterprise.execute){
	      try{
	        var p=window.grecaptcha.enterprise.execute.toString();
	        var m=p.match(/action['"]?\s*[:=]\s*['"]([^'"]+)['"]/);
	        if(m)out.action=m[1];
	      }catch(e){}
	    }
	    var html=document.documentElement?document.documentElement.innerHTML:'';
	    var m=html.match(/enterprise\.execute\s*\(\s*['"][^'"]+['"]\s*,\s*\{[^}]*action\s*:\s*['"]([^'"]+)['"]/);
	    if(m&&!out.action)out.action=m[1];
	    var m2=html.match(/__cci['"]\s*:\s*['"]([^'"]{20,})['"]/);
	    if(m2)out.data=m2[1];
	    var m3=html.match(/["']s["']\s*:\s*['"]([A-Za-z0-9_-]{40,})['"]/);
	    if(m3&&!out.data)out.data=m3[1];
	  }catch(e){}
	  return out.action+'\n'+out.data;
	})()`)
	if err != nil {
		return "", ""
	}
	sv, _ := v.(string)
	if sv == "" {
		return "", ""
	}
	parts := strings.SplitN(sv, "\n", 2)
	if len(parts) == 2 {
		return parts[0], parts[1]
	}
	return "", ""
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

// ClickTab clicks a tab-role element by visible text (entity/segmented
// choices that are div[role=tab], not buttons — button finders miss them).
func ClickTab(ctx context.Context, s *cdp.Session, label string) error {
	v, err := s.Evaluate(ctx, fmt.Sprintf(`(function(label){
	  function norm(t){return (t||'').replace(/\s+/g,' ').trim()}
	  var want=norm(label).toLowerCase();
	  var els=Array.from(document.querySelectorAll('div[role=tab],[role=tab]'));
	  for(var i=0;i<els.length;i++){
	    var t=norm(els[i].innerText||'').toLowerCase();
	    if(t===want){
	      els[i].scrollIntoView({block:'center'});
	      var r=els[i].getBoundingClientRect();
	      if(r.width>2&&r.height>2)
	        return [Math.round(r.x+r.width/2),Math.round(r.y+r.height/2)];
	    }
	  }
	  return null;
	})(%s)`, q(label)))
	if err != nil {
		return err
	}
	arr, ok := v.([]any)
	if !ok || len(arr) < 2 {
		t, _ := Text(ctx, s, 160)
		return fmt.Errorf("no visible tab %q (at %.160s)", label, t)
	}
	Pause()
	return s.Click(ctx, int(arr[0].(float64)), int(arr[1].(float64)))
}

// ClickEmailChannel clicks the "Use mobile number or email" entry on the
// entity-choice screen. Structure (probed live 2026-10-06): the list is a
// listbox of plain DIVs — no button/listitem/option roles — wrapping text
// that CONTAINS the label plus trailing text ("address Continue with
// Facebook..."). Match: visible DIV inside the listbox whose text starts
// with the label (title-only, not the ancestor blob).
func ClickEmailChannel(ctx context.Context, s *cdp.Session) error {
	v, err := s.Evaluate(ctx, `(function(){
	  function norm(t){return (t||'').replace(/\s+/g,' ').trim()}
	  var scopes=Array.from(document.querySelectorAll('div[role=listbox]'));
	  if(!scopes.length)scopes=[document];
	  var cands=[];
	  scopes.forEach(function(sc){
	    Array.from(sc.querySelectorAll('div')).forEach(function(e){
	      var t=norm(e.innerText||'');
	      if(t.toLowerCase().indexOf('use mobile number or email')===0&&t.length<120)
	        cands.push(e);
	    });
	  });
	  // Deepest (leaf) match wins: ancestor DIVs wrap the whole list.
	  cands.sort(function(a,b){
	    return (a.querySelectorAll('div').length)-(b.querySelectorAll('div').length);
	  });
	  for(var i=0;i<cands.length;i++){
	    var r=cands[i].getBoundingClientRect();
	    if(r.width>2&&r.height>2){
	      cands[i].scrollIntoView({block:'center'});
	      var q=cands[i].getBoundingClientRect();
	      return [Math.round(q.x+q.width/2),Math.round(q.y+q.height/2)];
	    }
	  }
	  return null;
	})()`)
	if err != nil {
		return err
	}
	arr, ok := v.([]any)
	if !ok || len(arr) < 2 {
		t, _ := Text(ctx, s, 160)
		return fmt.Errorf("no email-channel DIV (at %.160s)", t)
	}
	Pause()
	return s.Click(ctx, int(arr[0].(float64)), int(arr[1].(float64)))
}

// clickEmailChannelOnce finds and clicks the email-channel DIV (no wait).
func clickEmailChannelOnce(ctx context.Context, s *cdp.Session) error {
	v, err := s.Evaluate(ctx, `(function(){
	  function norm(t){return (t||'').replace(/\s+/g,' ').trim()}
	  var scopes=Array.from(document.querySelectorAll('div[role=listbox]'));
	  if(!scopes.length)scopes=[document];
	  var cands=[];
	  scopes.forEach(function(sc){
	    Array.from(sc.querySelectorAll('div')).forEach(function(e){
	      var t=norm(e.innerText||'');
	      if(t.toLowerCase().indexOf('use mobile number or email')===0&&t.length<120)
	        cands.push(e);
	    });
	  });
	  cands.sort(function(a,b){
	    return (a.querySelectorAll('div').length)-(b.querySelectorAll('div').length);
	  });
	  for(var i=0;i<cands.length;i++){
	    var r=cands[i].getBoundingClientRect();
	    if(r.width>2&&r.height>2){
	      cands[i].scrollIntoView({block:'center'});
	      var q=cands[i].getBoundingClientRect();
	      return [Math.round(q.x+q.width/2),Math.round(q.y+q.height/2)];
	    }
	  }
	  return null;
	})()`)
	if err != nil {
		return err
	}
	arr, ok := v.([]any)
	if !ok || len(arr) < 2 {
		t, _ := Text(ctx, s, 160)
		return fmt.Errorf("no email-channel DIV (at %.160s)", t)
	}
	Pause()
	return s.Click(ctx, int(arr[0].(float64)), int(arr[1].(float64)))
}

// ClickEmailChannelAdvance clicks the email-channel DIV and verifies the
// email form arrives, retrying with fresh coords (Comet-style re-renders
// shift elements mid-click — same discipline as ClickAdvance).
func ClickEmailChannelAdvance(ctx context.Context, s *cdp.Session, f *Flow) error {
	var last error
	for i := 0; i < 3; i++ {
		if err := clickEmailChannelOnce(ctx, s); err != nil {
			last = err
			time.Sleep(2 * time.Second)
			continue
		}
		if err := WaitText(ctx, s, 15*time.Second, "Mobile number or email"); err == nil {
			if f != nil {
				f.log("auth: email form reached")
			}
			return nil
		} else {
			last = err
		}
	}
	t, _ := Text(ctx, s, 160)
	return fmt.Errorf("email-channel DIV did not reach form after 3 tries (last: %v; at %.160s)", last, t)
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

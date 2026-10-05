package ui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/uchabokeria/autokey/automation/internal/cdp"
)

// Billing drives dashboard -> Billing -> Add payment method -> card modal
// -> Save -> back to API keys. All matches are text/placeholder-anchored;
// no ids/classes. The billing content lives inside a same-origin iframe
// (/api/billing/embed), so every finder here pierces iframes and resolves
// absolute viewport coords (iframe offset + inner rect).

// allText returns top document text plus each same-origin iframe's text.
// Top-level body.innerText never includes iframe content, so WaitText alone
// false-negatives on billing.
func allText(ctx context.Context, s *cdp.Session, n int) (string, error) {
	t, err := s.EvalString(ctx, `(function(){
	  function norm(t){return (t||'').replace(/\s+/g,' ').trim()}
	  var parts=[norm(document.body?document.body.innerText:'')];
	  Array.from(document.querySelectorAll('iframe')).forEach(function(f){
	    try{var d=f.contentDocument; if(d&&d.body)parts.push(norm(d.body.innerText));}
	    catch(e){}
	  });
	  return parts.join('\n---FRAME---\n');
	})()`)
	if err != nil {
		return "", err
	}
	if len(t) > n {
		t = t[:n]
	}
	return t, nil
}

// WaitAllText polls top+iframe text until any needle appears.
func WaitAllText(ctx context.Context, s *cdp.Session, timeout time.Duration, needles ...string) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		t, err := allText(ctx, s, 4000)
		if err == nil {
			low := strings.ToLower(t)
			for _, n := range needles {
				if strings.Contains(low, strings.ToLower(n)) {
					return nil
				}
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	t, _ := allText(ctx, s, 200)
	return fmt.Errorf("timeout waiting (incl. iframes) for %q (at %.200s)", needles, t)
}

// coordsInFrames finds a visible button/link by text in top document or any
// same-origin iframe, returning absolute viewport coords (iframe offset
// applied). Scrolls both the iframe element and the inner target into view.
func coordsInFrames(ctx context.Context, s *cdp.Session, label, kinds, mode string) (int, int, error) {
	v, err := s.Evaluate(ctx, fmt.Sprintf(`(function(label, kinds, mode){
	  function norm(t){return (t||'').replace(/\s+/g,' ').trim()}
	  function visible(r){return r.width>2&&r.height>2}
	  function match(el){
	    var t=norm(el.innerText||el.value||'').toLowerCase();
	    var want=norm(label).toLowerCase();
	    return mode==='exact' ? (t===want) : (t.indexOf(want)>=0);
	  }
	  function tagsFor(k){
	    if(k==='link')return ['A'];
	    if(k==='any')return ['BUTTON','A','INPUT','TEXTAREA','SELECT','DIV','SPAN'];
	    return ['BUTTON','A'];
	  }
	  function search(doc){
	    var tags=tagsFor(kinds);
	    var els=Array.prototype.slice.call(doc.querySelectorAll(tags.join(',')));
	    if(kinds==='button'){
	      els=els.concat(Array.prototype.slice.call(doc.querySelectorAll('div[role=button],[role=button]')));
	    }
	    for(var i=0;i<els.length;i++){
	      if(match(els[i])){
	        var r=els[i].getBoundingClientRect();
	        if(visible(r))return els[i];
	      }
	    }
	    return null;
	  }
	  var el=search(document);
	  if(el){el.scrollIntoView({block:'center'});var r=el.getBoundingClientRect();
	    return [Math.round(r.x+r.width/2),Math.round(r.y+r.height/2)];}
	  var frames=Array.prototype.slice.call(document.querySelectorAll('iframe'));
	  for(var f=0;f<frames.length;f++){
	    var d=null; try{d=frames[f].contentDocument;}catch(e){continue;}
	    if(!d)continue;
	    var inner=search(d);
	    if(inner){
	      try{frames[f].scrollIntoView({block:'center'});}catch(e){}
	      try{inner.scrollIntoView({block:'center'});}catch(e){}
	      var fr=frames[f].getBoundingClientRect();
	      var ir=inner.getBoundingClientRect();
	      // inner rect is relative to the iframe viewport; offset to top viewport
	      return [Math.round(fr.x+ir.x+ir.width/2),Math.round(fr.y+ir.y+ir.height/2)];
	    }
	  }
	  return null;
	})(%s,%s,%s)`, q(label), q(kinds), q(mode)))
	if err != nil {
		return 0, 0, err
	}
	arr, ok := v.([]any)
	if !ok || len(arr) < 2 {
		t, _ := allText(ctx, s, 160)
		return 0, 0, fmt.Errorf("no visible (incl. iframes) %s %q (at %.160s)", kinds, label, t)
	}
	return int(arr[0].(float64)), int(arr[1].(float64)), nil
}

// clickFrames clicks a text match in top doc or any iframe.
func clickFrames(ctx context.Context, s *cdp.Session, label, kinds, mode string) error {
	x, y, err := coordsInFrames(ctx, s, label, kinds, mode)
	if err != nil {
		return err
	}
	Pause()
	return s.Click(ctx, x, y)
}

// clickAdvanceFrames clicks and waits (iframe-aware) with fresh re-query retries.
func clickAdvanceFrames(ctx context.Context, s *cdp.Session, label, kinds, mode string, wait time.Duration, tries int, want ...string) error {
	var last error
	for i := 0; i < tries; i++ {
		if err := clickFrames(ctx, s, label, kinds, mode); err != nil {
			last = err
			time.Sleep(2 * time.Second)
			continue
		}
		if err := WaitAllText(ctx, s, wait, want...); err == nil {
			return nil
		} else {
			last = err
		}
	}
	t, _ := allText(ctx, s, 160)
	return fmt.Errorf("click %q did not reach %q after %d tries (last: %v; at %.160s)", label, want, tries, last, t)
}

// coordsByPlaceholder finds an input by placeholder text across frames,
// returning absolute viewport coords. Billing modal uses placeholders
// (Name on card / Card number / MM/YY / CVV), not <label>s.
func coordsByPlaceholder(ctx context.Context, s *cdp.Session, placeholder string) (int, int, error) {
	v, err := s.Evaluate(ctx, fmt.Sprintf(`(function(ph){
	  function visible(r){return r.width>2&&r.height>2}
	  function scan(doc){
	    var ins=Array.from(doc.querySelectorAll('input'));
	    for(var i=0;i<ins.length;i++){
	      var p=(ins[i].getAttribute('placeholder')||'');
	      if(p.toLowerCase().indexOf(ph.toLowerCase())>=0){
	        var r=ins[i].getBoundingClientRect();
	        if(visible(r))return ins[i];
	      }
	    }
	    return null;
	  }
	  var el=scan(document);
	  if(el){el.scrollIntoView({block:'center'});var r=el.getBoundingClientRect();
	    return [Math.round(r.x+r.width/2),Math.round(r.y+r.height/2)];}
	  var frames=Array.from(document.querySelectorAll('iframe'));
	  for(var f=0;f<frames.length;f++){
	    var d=null; try{d=frames[f].contentDocument;}catch(e){continue;}
	    if(!d)continue;
	    var inner=scan(d);
	    if(inner){
	      try{frames[f].scrollIntoView({block:'center'});}catch(e){}
	      try{inner.scrollIntoView({block:'center'});}catch(e){}
	      var fr=frames[f].getBoundingClientRect();
	      var ir=inner.getBoundingClientRect();
	      return [Math.round(fr.x+ir.x+ir.width/2),Math.round(fr.y+ir.y+ir.height/2)];
	    }
	  }
	  return null;
	})(%s)`, q(placeholder)))
	if err != nil {
		return 0, 0, err
	}
	arr, ok := v.([]any)
	if !ok || len(arr) < 2 {
		return 0, 0, fmt.Errorf("no input with placeholder %q", placeholder)
	}
	return int(arr[0].(float64)), int(arr[1].(float64)), nil
}

// typeByPlaceholder focuses a placeholder-anchored input and types with
// human jitter, reading back (iframe-aware) and retyping once on mismatch.
// NOTE: shared clickType's read-back uses top-document elementFromPoint,
// which is blind inside iframes (returns the <iframe>, never the input) —
// that path would always "mismatch" and double-type here. So this helper
// verifies via contentDocument instead.
func typeByPlaceholder(ctx context.Context, s *cdp.Session, placeholder, text string) error {
	x, y, err := coordsByPlaceholder(ctx, s, placeholder)
	if err != nil {
		return err
	}
	if err := s.Click(ctx, x, y); err != nil {
		return err
	}
	time.Sleep(400 * time.Millisecond)
	for _, ch := range text {
		if err := s.KeyPress(ctx, ch); err != nil {
			return err
		}
		TypeDelay()
	}
	time.Sleep(300 * time.Millisecond)
	v, err := valueByPlaceholder(ctx, s, placeholder)
	if err == nil && v != text {
		// Retype once: clear first (Ctrl+A + Backspace via select-all),
		// otherwise the second pass appends and garbles MM/YY.
		if err := clearByPlaceholder(ctx, s, placeholder); err != nil {
			return err
		}
		x, y, err := coordsByPlaceholder(ctx, s, placeholder)
		if err != nil {
			return err
		}
		if err := s.Click(ctx, x, y); err != nil {
			return err
		}
		time.Sleep(300 * time.Millisecond)
		for _, ch := range text {
			if err := s.KeyPress(ctx, ch); err != nil {
				return err
			}
			TypeDelay()
		}
		time.Sleep(300 * time.Millisecond)
	}
	return nil
}

// valueByPlaceholder reads an input's value across frames.
func valueByPlaceholder(ctx context.Context, s *cdp.Session, placeholder string) (string, error) {
	return s.EvalString(ctx, fmt.Sprintf(`(function(ph){
	  function scan(doc){
	    var ins=Array.from(doc.querySelectorAll('input'));
	    for(var i=0;i<ins.length;i++){
	      var p=(ins[i].getAttribute('placeholder')||'');
	      if(p.toLowerCase().indexOf(ph.toLowerCase())>=0)return ins[i].value||'';
	    }
	    return null;
	  }
	  var v=scan(document);
	  if(v!==null)return v;
	  var frames=Array.from(document.querySelectorAll('iframe'));
	  for(var f=0;f<frames.length;f++){
	    var d=null; try{d=frames[f].contentDocument;}catch(e){continue;}
	    if(!d)continue;
	    v=scan(d);
	    if(v!==null)return v;
	  }
	  return '';
	})(%s)`, q(placeholder)))
}

// clearByPlaceholder selects all text in the input and deletes it.
func clearByPlaceholder(ctx context.Context, s *cdp.Session, placeholder string) error {
	_, err := s.Evaluate(ctx, fmt.Sprintf(`(function(ph){
	  function scan(doc){
	    var ins=Array.from(doc.querySelectorAll('input'));
	    for(var i=0;i<ins.length;i++){
	      var p=(ins[i].getAttribute('placeholder')||'');
	      if(p.toLowerCase().indexOf(ph.toLowerCase())>=0)return ins[i];
	    }
	    return null;
	  }
	  var el=scan(document);
	  if(!el){
	    var frames=Array.from(document.querySelectorAll('iframe'));
	    for(var f=0;f<frames.length;f++){
	      var d=null; try{d=frames[f].contentDocument;}catch(e){continue;}
	      if(!d)continue;
	      el=scan(d);
	      if(el)break;
	    }
	  }
	  if(!el)return false;
	  el.focus(); el.select();
	  return true;
	})(%s)`, q(placeholder)))
	if err != nil {
		return err
	}
	// Trusted Backspace (no text payload: shared PressKey always sends
	// "\r", which would insert instead of delete).
	for _, typ := range []string{"keyDown", "keyUp"} {
		if _, err := s.Call(ctx, "Input.dispatchKeyEvent", map[string]any{
			"type": typ, "key": "Backspace", "code": "Backspace",
			"windowsVirtualKeyCode": 8, "nativeVirtualKeyCode": 8,
		}); err != nil {
			return err
		}
	}
	return nil
}

// routeWithParams rebuilds an app route from the live location, keeping
// ?team_id=&project_id=. Bare routes (no params) render shell-only, so a
// bare Goto is never valid; sidebar clicks carry the params but mis-land
// under Comet re-renders (observed: "Billing" click -> /status), while the
// router treats a param'd direct load identically to a sidebar click
// (fresh document request either way). Deterministic nav wins.
func routeWithParams(loc, route string) (string, error) {
	i := strings.Index(loc, "?")
	if i < 0 {
		return "", fmt.Errorf("no query params at %.120s", loc)
	}
	origin := loc
	if k := strings.Index(origin, "://"); k >= 0 {
		if j := strings.Index(origin[k+3:], "/"); j >= 0 {
			origin = origin[:k+3+j]
		}
	}
	if strings.Contains(loc, "/billing") {
		origin = loc[:strings.Index(loc, "/billing")]
	} else if strings.Contains(loc, "/api-keys") {
		origin = loc[:strings.Index(loc, "/api-keys")]
	} else if strings.Contains(loc, "/status") {
		origin = loc[:strings.Index(loc, "/status")]
	} else if strings.Contains(loc, "/usage") {
		origin = loc[:strings.Index(loc, "/usage")]
	}
	return origin + route + loc[i:], nil
}

// billing fills the add-card modal and saves. Card is a test PAN by default;
// real pool cards flow through the same args (flags/env, never logs).
func (f *Flow) billing(ctx context.Context, s *cdp.Session) error {
	f.log("billing: opening (param-preserving nav)")
	loc, err := Location(ctx, s)
	if err != nil {
		return fmt.Errorf("billing loc: %w", err)
	}
	target, err := routeWithParams(loc, "/billing")
	if err != nil {
		return fmt.Errorf("billing target: %w", err)
	}
	if err := s.Navigate(ctx, target, 6*time.Second); err != nil {
		return fmt.Errorf("billing nav: %w", err)
	}
	if err := WaitAllText(ctx, s, 30*time.Second, "Add payment method", "Pay as you go"); err != nil {
		return fmt.Errorf("billing page content: %w", err)
	}
	// Billing iframe boots async after nav (Relay boot stream).
	// Diagnose landing state before touching the modal.
	loc, _ = Location(ctx, s)
	f.log("billing: landed at %.160s", loc)
	iframes, _ := s.Evaluate(ctx, `(function(){return document.querySelectorAll('iframe').length})()`)
	f.log("billing: top-level iframe count: %v", iframes)
	if t, err := allText(ctx, s, 500); err == nil {
		f.log("billing: page text: %.500s", t)
	}
	// Wait for the modal trigger to be *clickable* (presence poll on
	// coords, not just text: text can flash from a half-booted frame
	// while the button element isn't queryable yet).
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, _, err := coordsInFrames(ctx, s, "Add payment method", "button", "exact"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t, _ := allText(ctx, s, 300)
			return fmt.Errorf("billing add button never clickable (at %.300s)", t)
		}
		time.Sleep(500 * time.Millisecond)
	}
	f.log("billing: opening add-card modal")
	if err := clickAdvanceFrames(ctx, s, "Add payment method", "button", "exact",
		15*time.Second, 5, "Card details"); err != nil {
		return fmt.Errorf("billing add modal: %w", err)
	}
	Pause()
	cardNum := f.CardNumber
	if cardNum == "" {
		cardNum = "5167460676832706"
	}
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, cardNum)
	if len(digits) < 12 {
		return fmt.Errorf("billing: card number must hold >=12 digits (got %d)", len(digits))
	}
	exp := f.CardExp
	if exp == "" {
		exp = "09/30"
	}
	cvv := f.CardCVV
	if cvv == "" {
		cvv = "311"
	}
	name := f.CardName
	if name == "" {
		name = f.First + " " + f.Last
	}
	f.log("billing: filling card (PAN never logged, last4 only on success)")
	for _, ph := range []struct{ holder, val string }{
		{"Name on card", name},
		{"Card number", cardNum},
		{"MM/YY", exp},
		{"CVV", cvv},
	} {
		if err := typeByPlaceholder(ctx, s, ph.holder, ph.val); err != nil {
			return fmt.Errorf("billing fill %q: %w", ph.holder, err)
		}
		Pause()
	}
	f.log("billing: saving")
	if err := clickFrames(ctx, s, "Save", "button", "exact"); err != nil {
		return fmt.Errorf("billing save click: %w", err)
	}
	// In-memory card state: modal closes, overview shows the card.
	if err := WaitAllText(ctx, s, 20*time.Second,
		"How you'll pay", "Payment methods", "Default"); err != nil {
		return fmt.Errorf("billing save confirm: %w", err)
	}
	last4 := cardNum[len(cardNum)-4:]
	f.log("billing: card saved ending in %s (no refresh: state is in-memory)", last4)
	// Back to API keys via the same param-preserving nav.
	loc, err = Location(ctx, s)
	if err != nil {
		return fmt.Errorf("billing loc: %w", err)
	}
	target, err = routeWithParams(loc, "/api-keys")
	if err != nil {
		return fmt.Errorf("billing -> api keys target: %w", err)
	}
	if err := s.Navigate(ctx, target, 6*time.Second); err != nil {
		return fmt.Errorf("billing -> api keys nav: %w", err)
	}
	if err := WaitAllText(ctx, s, 30*time.Second, "Create API key"); err != nil {
		// One retry via sidebar click (re-render race).
		if err2 := clickAdvanceFrames(ctx, s, "API keys", "button", "exact",
			20*time.Second, 2, "Create API key"); err2 != nil {
			return fmt.Errorf("billing -> api keys: %v / %v", err, err2)
		}
	}
	f.log("billing: back on API keys")
	return nil
}

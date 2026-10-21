package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/uchabokeria/autokey/automation/internal/cdp"
)

// Manual-flow doctrine (user-verified live 2026-10-19/20, encoded — DO
// NOT regress):
//   - Billing content lives in an OOP iframe (billing.dev.meta.ai), NOT
//     the top document. Top-doc text probes return NONE for in-frame
//     buttons; Page.getFrameTree omits OOPIFs. Resolve the frame via
//     /json/list (type iframe + billing URL) and drive it through its OWN
//     target websocket (Runtime.evaluate directly, no attach).
//   - Viewport coords = oopf-local + iframe offset. NEVER guess from a
//     screenshot: screenshot scale ≠ viewport scale (verified miss:
//     shot-math put the click at the button's right edge, no popup).
//     Resolve coords live inside the oopf, add the live iframe rect.
//   - NEVER scrollIntoView inside the frame (remounts Relay section →
//     "Loading billing..." loop). Scroll the TOP page only, if at all.
//   - NEVER refresh/navigate/reload the billing page (same remount loop).
//     One action → screenshot → pause. Loops are forbidden here.
//   - Xvfb zoom: operator zooms out to see the page; coords resolved live
//     are zoom-independent, but a zoomed-out run needs a fresh
//     no-touch verification pass before code changes (don't tune coords
//     to a zoomed screenshot).
//   - Order: surface present → Add payment method → popup (5-10s wait, it
//     loads slow) → location Next (USA/USD defaults) → card form → fill
//     → Save → "Card successfully saved" → business-name dialog → X
//     (never submit: legal-name attestation is human-only) → API keys.
//     Re-login ONLY for dead surface (spinner/blank), never when the
//     surface is present.
//   - Surface check MUST query the oopf text, not just top-doc. Verified
//     miss 2026-10-20: top-doc read 529 chars with no markers (button in
//     iframe, invisible to top-doc) → misjudged alive page as dead →
//     fatal logout. oopfText() below is the fix: markers in EITHER doc
//     = alive = drive add-card.
// oopfText reads the billing embed iframe's own document text via its
// target websocket (Runtime.evaluate directly, no attach — verified:
// page-session attach to OOPIFs is rejected, but the iframe's own
// /json/list socket answers). Returns "" when the frame is absent.
// Verified miss 2026-10-20: top-doc text (529 chars) held no markers
// while the button rendered in the iframe — top-doc-only checks
// misjudged an alive page as dead. Callers check BOTH docs.
func oopfText(ctx context.Context, port int) string {
	targets, err := cdp.ListTargets(ctx, port)
	if err != nil {
		return ""
	}
	var ws string
	for _, t := range targets {
		if t.Type == "iframe" && strings.Contains(t.URL, "billing") {
			ws = t.WebSocketDebuggerURL
			break
		}
	}
	if ws == "" {
		return ""
	}
	dctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	client, err := cdp.Dial(dctx, ws)
	if err != nil {
		return ""
	}
	defer func() { _ = client.Close() }()
	raw, err := client.Call(dctx, "Runtime.evaluate", map[string]any{
		"expression": "document.body?document.body.innerText.slice(0,2000):''",
		"returnByValue": true,
	}, "")
	if err != nil {
		return ""
	}
	var r struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return ""
	}
	return r.Result.Value
}
// frameNode mirrors the CDP frame tree (only id/url decoded).
type frameNode struct {
	Frame struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	} `json:"frame"`
	ChildFrames []frameNode `json:"childFrames"`
}

// billingFrameID finds the billing embed frame (same- or cross-origin).
// Returns id and url (url logged for diagnosis: mock vs live differ).
func billingFrameID(ctx context.Context, s *cdp.Session) (string, string, error) {
	raw, err := s.FrameTree(ctx)
	if err != nil {
		return "", "", err
	}
	var tree struct {
		FrameTree frameNode `json:"frameTree"`
	}
	if err := json.Unmarshal(raw, &tree); err != nil {
		return "", "", err
	}
	type hit struct{ id, url string }
	// Children first: the top page itself is often /billing?team_id=…
	// while the content lives in the embed child. Self-match only when no
	// child matches (single-frame pages).
	// Match the embed path specifically: the top page itself is often
	// /billing?team_id=… and must not self-match.
	var walk func(n frameNode) *hit
	walk = func(n frameNode) *hit {
		for _, c := range n.ChildFrames {
			if h := walk(c); h != nil {
				return h
			}
		}
		if strings.Contains(n.Frame.URL, "/api/billing/embed") {
			return &hit{n.Frame.ID, n.Frame.URL}
		}
		return nil
	}
	if h := walk(tree.FrameTree); h != nil {
		return h.id, h.url, nil
	}
	return "", "", fmt.Errorf("no billing frame in tree")
}

// frameDiag reports frame location/readyState plus subresource loads
// (names + durations; zero-size hints failure). Same-origin fetch probe of
// the embed URL with session cookies included when possible.
func frameDiag(ctx context.Context, s *cdp.Session, frameID string) (string, error) {
	cx, err := s.CreateIsolatedWorld(ctx, frameID)
	if err != nil {
		return "", err
	}
	return s.EvalStringIn(ctx, cx, `(async function(){
	  var info='href='+location.href+' rs='+document.readyState;
	  info+=' kids='+document.body?document.body.childElementCount:0;
	  var rs=[];
	  try{
	    var es=performance.getEntriesByType('resource');
	    for(var i=0;i<es.length;i++)rs.push(es[i].name.slice(-60)+':'+Math.round(es[i].duration)+'ms');
	  }catch(e){rs.push('perf-fail');}
	  info+=' res=['+rs.slice(-8).join(' ')+']';
	  try{
	    var r=await fetch(location.href,{credentials:'include',method:'HEAD'});
	    info+=' head='+r.status;
	  }catch(e){info+=' head-fail';}
	  return info;
	})()`)
}

// frameText reads the billing frame's body text via isolated world.
func frameText(ctx context.Context, s *cdp.Session, frameID string) (string, error) {
	cx, err := s.CreateIsolatedWorld(ctx, frameID)
	if err != nil {
		return "", err
	}
	return s.EvalStringIn(ctx, cx, `(document.body?document.body.innerText:'').replace(/\s+/g,' ')`)
}

// waitFrameText polls the billing frame until needles appear.
func waitFrameText(ctx context.Context, s *cdp.Session, frameID string, timeout time.Duration, needles ...string) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if t, err := frameText(ctx, s, frameID); err == nil {
			low := strings.ToLower(t)
			for _, n := range needles {
				if strings.Contains(low, strings.ToLower(n)) {
					return nil
				}
			}
		}
		time.Sleep(3 * time.Second)
	}
	t, _ := frameText(ctx, s, frameID)
	return fmt.Errorf("timeout waiting in billing frame for %q (at %.200s)", needles, t)
}

// frameRect returns the billing iframe element's viewport rect (top doc).
func frameRect(ctx context.Context, s *cdp.Session) ([4]int, error) {
	v, err := s.Evaluate(ctx, `(function(){
	  var fr=null;
	  Array.from(document.querySelectorAll('iframe')).forEach(function(f){
	    if((f.src||'').indexOf('billing')>=0)fr=f;
	  });
	  if(!fr)return null;
	  try{fr.scrollIntoView({block:'center'});}catch(e){}
	  var r=fr.getBoundingClientRect(); return [r.x,r.y,r.width,r.height];
	})()`)
	if err != nil {
		return [4]int{}, err
	}
	arr, ok := v.([]any)
	if !ok || len(arr) < 4 {
		return [4]int{}, fmt.Errorf("billing iframe not found in top doc")
	}
	var out [4]int
	for i := 0; i < 4; i++ {
		out[i] = int(arr[i].(float64))
	}
	return out, nil
}

// coordsInBillingFrame finds a text match inside the billing frame and maps
// it to absolute viewport coords (frame offset + inner rect).
func coordsInBillingFrame(ctx context.Context, s *cdp.Session, frameID, label, mode string) (int, int, error) {
	cx, err := s.CreateIsolatedWorld(ctx, frameID)
	if err != nil {
		return 0, 0, err
	}
	v, err := s.EvaluateIn(ctx, cx, fmt.Sprintf(`(function(label, mode){
	  function norm(t){return (t||'').replace(/\s+/g,' ').trim()}
	  var want=norm(label).toLowerCase();
	  var els=Array.from(document.querySelectorAll('button,a,div[role=button],[role=button],input'));
	  for(var i=0;i<els.length;i++){
	    var t=norm(els[i].innerText||els[i].value||'').toLowerCase();
	    var hit = mode==='exact' ? (t===want) : (t.indexOf(want)>=0);
	    var r=els[i].getBoundingClientRect();
	    if(hit&&r.width>2&&r.height>2){
	      try{els[i].scrollIntoView({block:'center'});}catch(e){}
	      var q=els[i].getBoundingClientRect();
	      return [Math.round(q.x+q.width/2),Math.round(q.y+q.height/2)];
	    }
	  }
	  return null;
	})(%s,%s)`, q(label), q(mode)))
	if err != nil {
		return 0, 0, err
	}
	arr, ok := v.([]any)
	if !ok || len(arr) < 2 {
		return 0, 0, fmt.Errorf("no billing-frame match %q", label)
	}
	fr, err := frameRect(ctx, s)
	if err != nil {
		return 0, 0, err
	}
	return fr[0] + int(arr[0].(float64)), fr[1] + int(arr[1].(float64)), nil
}

// inputCoordsInBillingFrame finds an input by placeholder in the frame.
func inputCoordsInBillingFrame(ctx context.Context, s *cdp.Session, frameID, placeholder string) (int, int, error) {
	cx, err := s.CreateIsolatedWorld(ctx, frameID)
	if err != nil {
		return 0, 0, err
	}
	v, err := s.EvaluateIn(ctx, cx, fmt.Sprintf(`(function(ph){
	  var ins=Array.from(document.querySelectorAll('input'));
	  for(var i=0;i<ins.length;i++){
	    var p=(ins[i].getAttribute('placeholder')||'');
	    if(p.toLowerCase().indexOf(ph.toLowerCase())>=0){
	      var r=ins[i].getBoundingClientRect();
	      if(r.width>2&&r.height>2){
	        try{ins[i].scrollIntoView({block:'center'});}catch(e){}
	        var q=ins[i].getBoundingClientRect();
	        return [Math.round(q.x+q.width/2),Math.round(q.y+q.height/2)];
	      }
	    }
	  }
	  return null;
	})(%s)`, q(placeholder)))
	if err != nil {
		return 0, 0, err
	}
	arr, ok := v.([]any)
	if !ok || len(arr) < 2 {
		return 0, 0, fmt.Errorf("no billing-frame input %q", placeholder)
	}
	fr, err := frameRect(ctx, s)
	if err != nil {
		return 0, 0, err
	}
	return fr[0] + int(arr[0].(float64)), fr[1] + int(arr[1].(float64)), nil
}

// valueInBillingFrame reads an input value inside the frame.
func valueInBillingFrame(ctx context.Context, s *cdp.Session, frameID, placeholder string) (string, error) {
	cx, err := s.CreateIsolatedWorld(ctx, frameID)
	if err != nil {
		return "", err
	}
	return s.EvalStringIn(ctx, cx, fmt.Sprintf(`(function(ph){
	  var ins=Array.from(document.querySelectorAll('input'));
	  for(var i=0;i<ins.length;i++){
	    var p=(ins[i].getAttribute('placeholder')||'');
	    if(p.toLowerCase().indexOf(ph.toLowerCase())>=0)return ins[i].value||'';
	  }
	  return '';
	})(%s)`, q(placeholder)))
}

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

// logFrameTree dumps every frame URL in the tree (OOPIFs included).
// The billing content may live in an OOPIF whose URL doesn't match the
// embed pattern — then per-frame search, not substring search, finds it.
// waitBillingFrame polls until the billing embed frame exists in the tree.
func logFrameTree(ctx context.Context, s *cdp.Session) string {
	raw, err := s.FrameTree(ctx)
	if err != nil {
		return "frametree-err: " + err.Error()
	}
	var tree struct {
		FrameTree frameNode `json:"frameTree"`
	}
	if err := json.Unmarshal(raw, &tree); err != nil {
		return "frametree-parse-err"
	}
	var out []string
	var walk func(n frameNode, d int)
	walk = func(n frameNode, d int) {
		out = append(out, fmt.Sprintf("d%d %s", d, n.Frame.URL))
		for _, c := range n.ChildFrames {
			walk(c, d+1)
		}
	}
	walk(tree.FrameTree, 0)
	return strings.Join(out, " | ")
}

func waitBillingFrame(ctx context.Context, s *cdp.Session, timeout time.Duration) (string, string, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if id, url, err := billingFrameID(ctx, s); err == nil {
			return id, url, nil
		}
		time.Sleep(3 * time.Second)
	}
	return "", "", fmt.Errorf("billing frame never appeared in frame tree")
}

// ClickBillingFrame clicks a text match inside the billing embed frame:
// ONE action, no loops, no refresh, no navigation, no scroll. Resolves
// the frame, clicks human-like at the in-frame coords, done. The caller
// screenshots + verifies; NOTHING here re-reads or re-renders.
// (Verified failure mode: scrollIntoView inside the coord finder remounts
// the Relay section into "Loading billing..." loop — so this path never
// scrolls. If the button is below the fold, the caller scrolls the TOP
// page first and re-resolves coords after.)
func ClickBillingFrame(ctx context.Context, s *cdp.Session, label string) error {
	fid, url, err := waitBillingFrame(ctx, s, 15*time.Second)
	if err != nil {
		return err
	}
	_ = url
	x, y, err := coordsInBillingFrameNoScroll(ctx, s, fid, label, "contains")
	if err != nil {
		return err
	}
	Pause()
	return s.HumanClick(ctx, x, y)
}

// coordsInBillingFrameNoScroll is coordsInBillingFrame WITHOUT the
// scrollIntoView call: scrolling inside the embed remounts the Relay
// section (verified: "Loading billing..." loop after a frame click).
// Caller ensures visibility by scrolling the TOP page first.
func coordsInBillingFrameNoScroll(ctx context.Context, s *cdp.Session, frameID, label, mode string) (int, int, error) {
	cx, err := s.CreateIsolatedWorld(ctx, frameID)
	if err != nil {
		return 0, 0, err
	}
	v, err := s.EvaluateIn(ctx, cx, fmt.Sprintf(`(function(label, mode){
	  function norm(t){return (t||'').replace(/\s+/g,' ').trim()}
	  var want=norm(label).toLowerCase();
	  var els=Array.from(document.querySelectorAll('button,a,div[role=button],[role=button],input'));
	  for(var i=0;i<els.length;i++){
	    var t=norm(els[i].innerText||els[i].value||'').toLowerCase();
	    var hit = mode==='exact' ? (t===want) : (t.indexOf(want)>=0);
	    var r=els[i].getBoundingClientRect();
	    if(hit&&r.width>2&&r.height>2){
	      return [Math.round(r.x+r.width/2),Math.round(r.y+r.height/2)];
	    }
	  }
	  return null;
	})(%s,%s)`, q(label), q(mode)))
	if err != nil {
		return 0, 0, err
	}
	arr, ok := v.([]any)
	if !ok || len(arr) < 2 {
		return 0, 0, fmt.Errorf("no billing-frame match %q", label)
	}
	fr, err := frameRect(ctx, s)
	if err != nil {
		return 0, 0, err
	}
	return fr[0] + int(arr[0].(float64)), fr[1] + int(arr[1].(float64)), nil
}

// clickFrameText clicks a text match inside the billing frame.
func clickFrameText(ctx context.Context, s *cdp.Session, frameID, label, mode string) error {
	x, y, err := coordsInBillingFrame(ctx, s, frameID, label, mode)
	if err != nil {
		return err
	}
	Pause()
	return s.Click(ctx, x, y)
}

// clickFrameAdvance clicks inside the billing frame and waits for want,
// retrying with fresh coords (re-renders shift elements mid-click).
func clickFrameAdvance(ctx context.Context, s *cdp.Session, frameID, label, mode string, wait time.Duration, tries int, want ...string) error {
	var last error
	for i := 0; i < tries; i++ {
		if err := clickFrameText(ctx, s, frameID, label, mode); err != nil {
			last = err
			time.Sleep(2 * time.Second)
			continue
		}
		if err := waitFrameText(ctx, s, frameID, wait, want...); err == nil {
			return nil
		} else {
			last = err
		}
	}
	t, _ := frameText(ctx, s, frameID)
	return fmt.Errorf("billing click %q did not reach %q after %d tries (last: %v; at %.200s)", label, want, tries, last, t)
}

// typePlaceholderFrame types into a placeholder-anchored input in the billing
// frame, verifying via frame read-back and clearing+retyping once on mismatch
// (a blind retype would append and garble MM/YY).
func typePlaceholderFrame(ctx context.Context, s *cdp.Session, frameID, placeholder, text string) error {
	x, y, err := inputCoordsInBillingFrame(ctx, s, frameID, placeholder)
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
	if v, err := valueInBillingFrame(ctx, s, frameID, placeholder); err == nil && v != text {
		cx, err := s.CreateIsolatedWorld(ctx, frameID)
		if err != nil {
			return err
		}
		if _, err := s.EvaluateIn(ctx, cx, fmt.Sprintf(`(function(ph){
		  var ins=Array.from(document.querySelectorAll('input'));
		  for(var i=0;i<ins.length;i++){
		    var p=(ins[i].getAttribute('placeholder')||'');
		    if(p.toLowerCase().indexOf(ph.toLowerCase())>=0){ins[i].focus();ins[i].select();return true;}
		  }
		  return false;
		})(%s)`, q(placeholder))); err != nil {
			return err
		}
		for _, typ := range []string{"keyDown", "keyUp"} {
			if _, err := s.Call(ctx, "Input.dispatchKeyEvent", map[string]any{
				"type": typ, "key": "Backspace", "code": "Backspace",
				"windowsVirtualKeyCode": 8, "nativeVirtualKeyCode": 8,
			}); err != nil {
				return err
			}
		}
		x, y, err := inputCoordsInBillingFrame(ctx, s, frameID, placeholder)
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

// axCoordsFor locates a control by name in the ACCESSIBILITY TREE and
// returns viewport coords. The AX tree sees what DOM APIs can't (closed
// shadow roots): pixels render while innerText/querySelector stay blind.
// Flow: getFullAXTree → find StaticText/Button node whose name matches →
// backendDOMNodeId → DOM.getContentQuads → center.
func axCoordsFor(ctx context.Context, s *cdp.Session, label, mode string) (int, int, error) {
	raw, err := s.Call(ctx, "Accessibility.getFullAXTree", map[string]any{"depth": 30})
	if err != nil {
		return 0, 0, err
	}
	var tree struct {
		Nodes []struct {
			NodeID string `json:"nodeId"`
			Role   struct {
				Value string `json:"value"`
			} `json:"role"`
			Name struct {
				Value string `json:"value"`
			} `json:"name"`
			BackendDOMNodeID float64 `json:"backendDOMNodeId"`
			Ignored          bool    `json:"ignored"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(raw, &tree); err != nil {
		return 0, 0, err
	}
	norm := func(t string) string {
		return strings.Join(strings.Fields(t), " ")
	}
	want := strings.ToLower(norm(label))
	for _, n := range tree.Nodes {
		if n.Ignored || n.BackendDOMNodeID == 0 {
			continue
		}
		name := strings.ToLower(norm(n.Name.Value))
		hit := name == want
		if mode != "exact" {
			hit = strings.Contains(name, want)
		}
		if !hit {
			continue
		}
		qraw, err := s.Call(ctx, "DOM.getContentQuads", map[string]any{"backendNodeId": n.BackendDOMNodeID})
		if err != nil {
			continue
		}
		var q struct {
			Quads [][]float64 `json:"quads"`
		}
		if err := json.Unmarshal(qraw, &q); err != nil || len(q.Quads) == 0 || len(q.Quads[0]) < 8 {
			continue
		}
		quad := q.Quads[0]
		cx := (quad[0] + quad[2] + quad[4] + quad[6]) / 4
		cy := (quad[1] + quad[3] + quad[5] + quad[7]) / 4
		return int(cx), int(cy), nil
	}
	return 0, 0, fmt.Errorf("no AX node %q", label)
}

// axButtonNames lists up to n button/link names from the AX tree plus the
// total node count. Temporary diagnostic for the DOM-blind billing content.
func axButtonNames(ctx context.Context, s *cdp.Session, n int) []string {
	raw, err := s.Call(ctx, "Accessibility.getFullAXTree", map[string]any{"depth": 30})
	if err != nil {
		return []string{"ax-tree-error: " + err.Error()}
	}
	var tree struct {
		Nodes []struct {
			Role struct {
				Value string `json:"value"`
			} `json:"role"`
			Name struct {
				Value string `json:"value"`
			} `json:"name"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(raw, &tree); err != nil {
		return []string{"ax-parse-error: " + err.Error()}
	}
	out := []string{fmt.Sprintf("ax-nodes=%d", len(tree.Nodes))}
	for _, nd := range tree.Nodes {
		if nd.Role.Value == "button" || nd.Role.Value == "link" {
			if name := strings.Join(strings.Fields(nd.Name.Value), " "); name != "" {
				out = append(out, name)
			}
		}
		if len(out) > n {
			break
		}
	}
	return out
}

// typeTopHolder types into a placeholder-anchored top-document input with
// human jitter, verifying the value and clearing+retyping once on mismatch.
func typeTopHolder(ctx context.Context, s *cdp.Session, placeholder, text string) error {
	v, err := s.Evaluate(ctx, fmt.Sprintf(`(function(ph){
	  var ins=Array.from(document.querySelectorAll('input'));
	  for(var i=0;i<ins.length;i++){
	    var p=(ins[i].getAttribute('placeholder')||'');
	    if(p.toLowerCase().indexOf(ph.toLowerCase())>=0){
	      var r=ins[i].getBoundingClientRect();
	      if(r.width>2&&r.height>2){
	        try{ins[i].scrollIntoView({block:'center'});}catch(e){}
	        var q=ins[i].getBoundingClientRect();
	        return [Math.round(q.x+q.width/2),Math.round(q.y+q.height/2)];
	      }
	    }
	  }
	  return null;
	})(%s)`, q(placeholder)))
	if err != nil {
		return err
	}
	arr, ok := v.([]any)
	if !ok || len(arr) < 2 {
		return fmt.Errorf("no top input with placeholder %q", placeholder)
	}
	x, y := int(arr[0].(float64)), int(arr[1].(float64))
	if err := clickType(ctx, s, x, y, text); err != nil {
		return err
	}
	// Verify (top-doc read-back works here: no iframe in the way).
	got, err := s.EvalString(ctx, fmt.Sprintf(`(function(ph){
	  var ins=Array.from(document.querySelectorAll('input'));
	  for(var i=0;i<ins.length;i++){
	    var p=(ins[i].getAttribute('placeholder')||'');
	    if(p.toLowerCase().indexOf(ph.toLowerCase())>=0)return ins[i].value||'';
	  }
	  return '';
	})(%s)`, q(placeholder)))
	if err == nil && got != text {
		return fmt.Errorf("top input %q mismatch after fill (len %d vs %d)", placeholder, len(got), len(text))
	}
	return err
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
	f.log("billing: opening (banner CTA first, param-nav fallback)")
	loc, err := Location(ctx, s)
	if err != nil {
		return fmt.Errorf("billing loc: %w", err)
	}
	onBilling := strings.Contains(loc, "/billing")
	// The dashboard banner "Go to billing" may drive a top-level (non
	// iframe) billing flow with different labels — prefer it when present.
	if !onBilling {
		// The banner renders async after the dashboard lands — poll for
		// it briefly before falling back to param-nav.
		bannerDeadline := time.Now().Add(15 * time.Second)
		for {
			if ok, _ := HasText(ctx, s, "Go to billing", "button", "contains"); ok {
				break
			}
			if time.Now().After(bannerDeadline) {
				break
			}
			time.Sleep(time.Second)
		}
		if t, terr := Text(ctx, s, 600); terr == nil {
			f.log("billing: dashboard text: %.300s", t)
		}
		if ok, _ := HasText(ctx, s, "Go to billing", "button", "contains"); ok {
			f.log("billing: trying banner CTA")
			if err := ClickText(ctx, s, "Go to billing", "button", "contains"); err != nil {
				f.log("billing: CTA click: %v", err)
			} else {
				time.Sleep(8 * time.Second)
				if loc2, err := Location(ctx, s); err == nil {
					f.log("billing: CTA landed at %.160s", loc2)
					loc = loc2
					onBilling = strings.Contains(loc2, "/billing")
				}
			}
		}
	}
	if !onBilling {
		// Confirm-dialog settle: auth.meta.com may have confirmed without
		// navigating yet — the handoff to dev.meta.ai lands here. Wait for
		// either host state before routing.
		if strings.Contains(loc, "auth.meta.com") {
			f.log("billing: waiting for post-confirm handoff")
			if err := WaitText(ctx, s, 30*time.Second, "Confirm your details", "API keys", "Create API key"); err != nil {
				t, _ := Text(ctx, s, 200)
				return fmt.Errorf("billing post-confirm: %w (at %.200s)", err, t)
			}
			if err := CaptchaCheck(ctx, s, f.ShotDir+"/billing.png"); err != nil {
				return err
			}
			loc, _ = Location(ctx, s)
			if strings.Contains(loc, "/onboarding") {
				f.log("billing: confirm landed on onboarding")
				if err := f.onboarding(ctx, s); err != nil {
					return err
				}
				if err := f.uploadPhoto(ctx, s); err != nil {
					return err
				}
				loc, _ = Location(ctx, s)
			}
		}
		if !strings.Contains(loc, "/billing") {
			// ONE-SHOT initial nav (dashboard→billing). Not a loop: runs
			// at most once per billing() call; no retries/reloads after.
			target, terr := routeWithParams(loc, "/billing")
			if terr != nil {
				return fmt.Errorf("billing target: %w", terr)
			}
			if terr := s.Navigate(ctx, target, 6*time.Second); terr != nil {
				return fmt.Errorf("billing nav: %w", terr)
			}
		}
	}
	// Lifecycle: mark the page active so background throttling never gates
	// timers/lazy iframes (belt and suspenders next to the launch flags).
	_, _ = s.Call(ctx, "Page.setWebLifecycleState", map[string]any{"state": "active"})
	// PRISTINE PAGE: no viewport override, no sweep, no nudge screenshots.
	// Every "render forcing" trick tried so far correlated with the section
	// never booting (layout thrash plausibly remounts it faster than it can
	// load). Sit still, poll sparsely, let the app boot on its own terms.
	// No scroll nudges: sit still at scroll 0 for the whole wait.
	// Growth probe while waiting (small reads, sparse). NOTE: tight CDP
	// polling starves Relay boot — top-text sat frozen at len=419 for 100s
	// of 500ms polls, then rendered the moment polling stopped (fail
	// screenshot). So poll every 5s with small payloads and let the page
	// breathe. Same for the frame-tree wait (3s).
	probeGrowth := func(tag string) {
		t, _ := Text(ctx, s, 4000)
		f.log("billing: %s top-text len=%d", tag, len(t))
	}
	// Content strategy: live renders billing in the top document (the
	// embed frame is a boot helper that may never appear); the mock also
	// exposes it top-side. Prefer top-doc when its markers show up;
	// otherwise drive the embed frame (sandbox-safe via isolated world).
	// Surface decision on TOP-doc text only (WaitAllText sees iframe text
	// too, which would misroute iframe content to top-doc finders). The
	// fail screenshot proves content renders eventually — slower under
	// automation than in hand-driven runs — so allow 100s before falling
	// back to the embed frame. Growth probe shows the boot curve.
	probeGrowth("nav+6s")
	// recovered guards the ONE re-login per run (spinner >15s). Never
	// per-round: round 1 must not auto-fire when the surface is alive.
	recovered := false
	// Rounds: the section boots flakily (backend-dependent). Each round waits
	// for top markers, probes AX, then the embed frame; between rounds the
	// page reloads for a fresh boot. Mock resolves round 1 via frame.
	// (Dead-session gate lives in Run's handoff router, before billing is
	// even called — ?error= and token-exchange-failed never reach here.)
	// Recovery recipe (user-verified live): a stuck "Loading billing..."
	// spinner resolves by LOGGING OUT + LOGGING BACK IN (re-auth refreshes
	// session/entitlement), then the human check, a ~10s blank page, and
	// finally the payment section. So: spinner -> patient wait (round 1);
	// persistent spinner -> full re-login recovery (round 2+); error state
	// -> Try-again (every round).
	// Blank-white patience: post-login blank pages settle on their own —
	// never verdict on an empty read; only on stable non-spinner text.
	// NOTE (verified 2026-10-09): lab runs show the embed iframe present in
	// DOM but the renderer NEVER FIRES its request (zero api/billing/embed
	// in network events across 5 rounds). Not a boot race — the load never
	// starts. Recovery re-login is still correct (fresh session CAN boot
	// it), but a no-request iframe after re-login means backend refusal,
	// not a client timing problem.
	// ADDENDUM (user-verified live ladder 6f1b, 2026-10-12): the recipe
	// that actually boots billing is captcha FIRST, then the section:
	// shield fires on re-login ("Confirm you're human" + Continue) →
	// manual captcha → ~10s blank → payment section boots → card fills
	// → key mints. Without the human check the spinner never resolves
	// (backend withholds entitlement) and the embed never fires. So a
	// no-request iframe + no captcha after re-login = the session is too
	// clean (proxy egress bypassing the check is the prime suspect) —
	// never a client timing problem. Dead-ends already tried, do NOT
	// repeat: render-forcing tricks (viewport override, sweep, nudge
	// screenshots — layout thrash remounts the section faster than it
	// loads), tight CDP polling (starves Relay boot), embed contentWindow
	// reload kicks (no request fires to kick), scrolling the frame into
	// view (lazy-boot theory disproven: request never starts).
for round := 0; round < 5; round++ {
		// Surface check FIRST (user rule, verified live 2026-10-20):
		// the banner CTA sometimes lands on a FULLY BOOTED billing
		// page ("Add payment method" present, no spinner). Then there
		// is NOTHING to recover — drive add-card immediately. Logging
		// out here destroys a working session and lands on the
		// logged-out landing (verified miss). Re-login recovery is
		// ONLY for a dead surface (spinner/blank/frame never loads
		// after patient waiting). Screenshot each round for check-ins.
		_ = s.Screenshot(ctx, fmt.Sprintf("%s/billing-round%d.png", f.ShotDir, round+1))
		// Markers in EITHER doc = alive. Top-doc text can never hold
		// the button (OOPIF); oopfText reads the embed frame's own doc.
		// Verified miss 2026-10-20: top-doc-only check saw 529 chars,
		// no markers, no spinner → fell through to fatal logout of a
		// fully booted page (button rendered in iframe below fold).
		topText, _ := Text(ctx, s, 4000)
		frameText := ""
		if f.DevToolsPort != 0 {
			frameText = oopfText(ctx, f.DevToolsPort)
		}
		combined := topText + "\n" + frameText
		if combined != "\n" {
			// Dead-surface markers: spinner ONLY. Length checks are
			// BANNED here (verified miss 2026-10-20: a fully booted
			// page with the button below the fold reads 500ish chars
			// and was misjudged dead → fatal logout of a working
			// session). Markers present = alive = drive add-card.
			dead := strings.Contains(combined, "Loading billing")
			for _, n := range []string{"Add payment method", "Pay as you go", "Card details"} {
				if strings.Contains(combined, n) && !dead {
					f.log("billing: surface present on first try, driving add-card (no relogin, never logout a working session)")
					return f.billingAddCard(ctx, s)
				}
			}
		}
		if round == 1 {
			// Recovery round (dead surface only — spinner >15s): ONE
			// re-login per RUN (guarded by `recovered`, not by round).
			// Reuses f.auth (OTP-file feed must be re-armed by the
			// caller: delete the consumed file before re-running).
			// NEVER fires when the surface is present (that returns
			// above before reaching here). Second dead verdict after
			// recovery = fail loud, never loop.
			if recovered {
				_ = s.Screenshot(ctx, f.ShotDir+"/billing-spinner-dead.png")
				return fmt.Errorf("billing: spinner persisted after re-login recovery (dead surface, not retrying)")
			}
			recovered = true
			f.log("billing: recovery round — re-login to refresh session")
			if rerr := f.relogin(ctx, s); rerr != nil {
				// Captcha during re-login is EXPECTED here (the human check
				// fires post-login per the recipe): surface it distinctly so
				// the operator knows to solve and resume, not to debug.
				if berr, ok := rerr.(*BlockedError); ok {
					return fmt.Errorf("billing: re-login hit human check (solve in browser, then resume): %w", berr)
				}
				return fmt.Errorf("billing: re-login recovery: %w", rerr)
			}
		// Post-login landings vary (dashboard / onboarding / confirm):
		// route back to billing via the same entry logic. A post-login
		// BLANK page (~10s per recipe) settles on its own — wait for any
		// stable state before routing, never verdict on emptiness.
		// NOTE: relogin() already settles (dashboard-skip or confirm
		// markers) — never re-wait here. The old WaitText duplicated
		// the check with a narrower marker set ("API keys" alone wasn't
		// in it) and killed healthy dashboard landings. Route directly.
		f.log("billing: post-login settle (blank-page patience)")
		_ = WaitText(ctx, s, 30*time.Second,
			"Confirm your details", "API keys", "Create API key", "How will you use the Model API", "Hello ")
			if err := CaptchaCheck(ctx, s, f.ShotDir+"/relogin-settle.png"); err != nil {
				return fmt.Errorf("billing: human check after re-login (solve in browser, then resume): %w", err)
			}
			loc, _ = Location(ctx, s)
			if !strings.Contains(loc, "/billing") {
				if t, _ := Text(ctx, s, 600); strings.Contains(strings.ToLower(t), "token exchange failed") ||
					strings.Contains(strings.ToLower(t), "sign-in failed") {
					return fmt.Errorf("billing: dead session after re-login (token exchange failed)")
				}
				// ONE-SHOT post-relogin return. Runs at most once per
				// recovery; recovery itself runs at most once per run.
				target, terr := routeWithParams(loc, "/billing")
				if terr != nil {
					return fmt.Errorf("billing: recovery nav: %w", terr)
				}
				if terr := s.Navigate(ctx, target, 6*time.Second); terr != nil {
					return fmt.Errorf("billing: recovery nav: %w", terr)
				}
			}
		}
		// Spinner rule (user-verified 2026-10-20): spinner persisting
		// >15s = dead surface → recovery below. Quick spinner = booting,
		// keep waiting. Surface (either doc) during the wait → drive
		// immediately. NEVER reload/refresh/navigate (verified: zero
		// effect; reloads remount Relay into the same spinner).
		spinnerDeadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(spinnerDeadline) {
			time.Sleep(3 * time.Second)
			t2, _ := Text(ctx, s, 4000)
			f2 := ""
			if f.DevToolsPort != 0 {
				f2 = oopfText(ctx, f.DevToolsPort)
			}
			c2 := t2 + "\n" + f2
			if !strings.Contains(c2, "Loading billing") {
				break
			}
			for _, n := range []string{"Add payment method", "Pay as you go", "Card details"} {
				if strings.Contains(c2, n) {
					f.log("billing: surfaced during spinner wait, driving add-card")
					return f.billingAddCard(ctx, s)
				}
			}
		}
		// Frame readiness: no-touch check (NO contentWindow reload —
		// verified: reload kicks remount Relay into the spinner loop).
		// If the embed target exists, the oopf surface check at the top
		// of the next round will find its markers. Just wait, breathe.
		if _, _, ferr := waitBillingFrame(ctx, s, 10*time.Second); ferr != nil {
			f.log("billing: round %d/5 no frame yet", round+1)
		} else {
			f.log("billing: round %d/5 frame present, waiting boot", round+1)
		}
		time.Sleep(10 * time.Second)
	}
	// Rounds exhausted: fail loud with both docs' state.
	{
		t, _ := Text(ctx, s, 300)
		ft := ""
		if f.DevToolsPort != 0 {
			ft = oopfText(ctx, f.DevToolsPort)
		}
		_ = s.Screenshot(ctx, f.ShotDir+"/billing-never-booted.png")
		return fmt.Errorf("billing: no surface after 5 rounds (top %.200s; frame %.200s)", t, ft)
	}

}

// Surface drivers are top-doc (verified live: the booted surface
	// exposes its markers where Text() sees them; the OOPIF path is
	// handled inside billingAddCard via live coords + iframe offset).
	// NO frame branch, NO scrollIntoView, NO reload kicks anywhere.

func (f *Flow) billingAddCard(ctx context.Context, s *cdp.Session) error {
	// Full-OOPIF add-card (user-verified live 2026-10-20, the proven path):
	// the billing surface + all popups render inside billing.dev.meta.ai.
	// Top-doc clicks CANNOT reach them (verified: ClickAdvance on "Add
	// payment method" never fires; guessed viewport coords miss). Every
	// step resolves live coords INSIDE the oopf + iframe offset, clicks
	// in-oopf (el.click()) or HumanClick at viewport coords. NO scroll
	// inside the frame, NO refresh/navigate/reload anywhere. Screenshots
	// at every stage (operator check-ins). Card: NEVER fill ZIP (backend
	// rejects with ZIP set; verified 2026-10-20). CVV 167.
	// stale dialog (user-verified live 2026-10-21, screenshot): Meta
	// sometimes shows "This content is no longer available" (stale
	// nonce/expired link) over the billing surface INSTEAD of the
	// payment section. Dismiss with OK (oopf, top-doc fallback), then
	// retry the whole add-card sequence. Bounded: 2 attempts, then fail
	// loud. No refresh/navigate — OK click + re-drive only.
	for attempt := 1; attempt <= 2; attempt++ {
		if ft := f.oopfTextNow(ctx, s); strings.Contains(ft, "no longer available") {
			f.log("billing: stale-content dialog, OK dismiss (attempt %d/2)", attempt)
			_ = s.Screenshot(ctx, fmt.Sprintf("%s/billing-stale%d.png", f.ShotDir, attempt))
			if err := f.oopfClick(ctx, s, "OK"); err != nil {
				_ = ClickText(ctx, s, "OK", "button", "exact")
			}
			time.Sleep(5 * time.Second)
			continue
		}
		return f.billingAddCardAttempt(ctx, s)
	}
	return fmt.Errorf("billing: stale-content dialog persisted after OK dismiss (2 attempts)")
}

func (f *Flow) billingAddCardAttempt(ctx context.Context, s *cdp.Session) error {
	_ = s.Screenshot(ctx, f.ShotDir+"/billing-surface.png")
	f.log("billing: opening add-card modal (oopf)")
	if err := f.oopfClick(ctx, s, "Add payment method"); err != nil {
		_ = s.Screenshot(ctx, f.ShotDir+"/billing-modal-fail.png")
		return fmt.Errorf("billing add modal: %w", err)
	}
	// Popup loads slow (5-10s): wait for location gate OR card form.
	if err := f.oopfWait(ctx, s, 30*time.Second, "Select location and currency", "Card details", "Name on card"); err != nil {
		_ = s.Screenshot(ctx, f.ShotDir+"/billing-modal-fail.png")
		return fmt.Errorf("billing modal never rendered: %w", err)
	}
	_ = s.Screenshot(ctx, f.ShotDir+"/billing-modal.png")
	// Location gate (sometimes skipped when location already set):
	// Country USA + Currency USD defaults, click Next in-oopf.
	if ft := f.oopfTextNow(ctx, s); strings.Contains(ft, "Select location and currency") {
		f.log("billing: location gate, Next with defaults (USA/USD)")
		if err := f.oopfClick(ctx, s, "Next"); err != nil {
			_ = s.Screenshot(ctx, f.ShotDir+"/billing-location-fail.png")
			return fmt.Errorf("billing location gate: %w", err)
		}
		if err := f.oopfWait(ctx, s, 30*time.Second, "Card details", "Name on card"); err != nil {
			_ = s.Screenshot(ctx, f.ShotDir+"/billing-location-fail.png")
			return fmt.Errorf("billing card form never rendered: %w", err)
		}
	}
	_ = s.Screenshot(ctx, f.ShotDir+"/billing-cardform.png")
	name := f.CardName
	if name == "" {
		name = f.First + " " + f.Last
	}
	cardNum := f.CardNumber
	if cardNum == "" {
		cardNum = "4413576585539077"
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
		exp = "09/31"
	}
	cvv := f.CardCVV
	if cvv == "" {
		cvv = "375"
	}
	f.log("billing: filling card in-oopf (PAN never logged, last4 only on success; NEVER zip)")
	for _, fv := range []struct{ holder, val string }{
		{"Name on card", name},
		{"Card number", cardNum},
		{"MM/YY", exp},
		{"CVV", cvv},
	} {
		if err := f.oopfFill(ctx, s, fv.holder, fv.val); err != nil {
			_ = s.Screenshot(ctx, f.ShotDir+"/billing-fill-fail.png")
			return fmt.Errorf("billing fill %q: %w", fv.holder, err)
		}
		time.Sleep(time.Second)
	}
	_ = s.Screenshot(ctx, f.ShotDir+"/billing-filled.png")
	f.log("billing: saving (in-oopf click)")
	if err := f.oopfClick(ctx, s, "Save"); err != nil {
		_ = s.Screenshot(ctx, f.ShotDir+"/billing-save-fail.png")
		return fmt.Errorf("billing save click: %w", err)
	}
	// Post-save: "Card successfully saved" → sometimes a business-name
	// dialog follows → X close (NEVER submit: legal-name attestation is
	// human-only). Then verify the card landed.
	if err := f.oopfWait(ctx, s, 30*time.Second,
		"successfully saved", "Business name", "has been added"); err != nil {
		_ = s.Screenshot(ctx, f.ShotDir+"/billing-save-wait.png")
		return fmt.Errorf("billing save confirm: %w", err)
	}
	_ = s.Screenshot(ctx, f.ShotDir+"/billing-saved.png")
	if ft := f.oopfTextNow(ctx, s); strings.Contains(ft, "Business name") {
		f.log("billing: business-name dialog, X close without submit")
		if err := f.oopfClick(ctx, s, "Close"); err != nil {
			// Fallback: top-doc Escape (dialog may render top-side).
			if err := s.PressKey(ctx, "Escape"); err != nil {
				f.log("billing: escape: %v", err)
			}
			time.Sleep(2 * time.Second)
		}
	}
	last4 := digits[len(digits)-4:]
	f.log("billing: card saved ending in %s (no refresh: state is in-memory)", last4)
	// Last mile (user-verified live 2026-10-20): after card save the
	// flow sits on /billing, but key creation lives on /api-keys.
	// Navigate there param-preserving (ONE-SHOT, same pattern as the
	// entry navs — not a loop), wait for the surface, screenshot.
	// Verified miss: apiKey() ran on /billing and died on "no visible
	// button Create API key". The restriction banner ("temporary hold
	// failed") is NON-BLOCKING for minting (verified: key minted
	// despite it) — log it, never fail on it.
	loc, err := Location(ctx, s)
	if err != nil {
		return fmt.Errorf("billing loc: %w", err)
	}
	target, terr := routeWithParams(loc, "/api-keys")
	if terr != nil {
		return fmt.Errorf("billing -> api keys target: %w", terr)
	}
	if terr := s.Navigate(ctx, target, 6*time.Second); terr != nil {
		return fmt.Errorf("billing -> api keys nav: %w", terr)
	}
	if err := WaitAllText(ctx, s, 30*time.Second, "Create API key"); err != nil {
		loc2, err2 := Location(ctx, s)
		if err2 != nil {
			return fmt.Errorf("billing -> api keys: %v / %v", err, err2)
		}
		target2, err2 := routeWithParams(loc2, "/api-keys")
		if err2 != nil {
			return fmt.Errorf("billing -> api keys: %v / %v", err, err2)
		}
		if err2 := s.Navigate(ctx, target2, 6*time.Second); err2 != nil {
			return fmt.Errorf("billing -> api keys: %v / %v", err, err2)
		}
		if err2 := WaitAllText(ctx, s, 30*time.Second, "Create API key"); err2 != nil {
			return fmt.Errorf("billing -> api keys: %v / %v", err, err2)
		}
	}
	if t, _ := Text(ctx, s, 600); strings.Contains(strings.ToLower(t), "temporary hold") ||
		strings.Contains(strings.ToLower(t), "restricted") {
		f.log("billing: restriction banner present (non-blocking for minting, continuing)")
	}
	_ = s.Screenshot(ctx, f.ShotDir+"/billing-apikeys.png")
	f.log("billing: back on API keys")
	return nil
}

// oopf helpers: drive the billing embed iframe through its OWN target
// websocket (verified live 2026-10-20 — the only path that reaches
// in-frame buttons; page-session attach is rejected, top-doc DOM is
// blind, FrameTree omits OOPIFs, guessed coords miss).

// oopfSocket dials the billing embed iframe's own target websocket.
func (f *Flow) oopfSocket(ctx context.Context) (*cdp.Client, error) {
	if f.DevToolsPort == 0 {
		return nil, fmt.Errorf("no DevToolsPort (OOPIF drive unavailable)")
	}
	targets, err := cdp.ListTargets(ctx, f.DevToolsPort)
	if err != nil {
		return nil, err
	}
	for _, t := range targets {
		if t.Type == "iframe" && strings.Contains(t.URL, "billing") {
			dctx, cancel := context.WithTimeout(ctx, 12*time.Second)
			defer cancel()
			client, err := cdp.Dial(dctx, t.WebSocketDebuggerURL)
			if err != nil {
				continue
			}
			return client, nil
		}
	}
	return nil, fmt.Errorf("no billing OOPIF target")
}

// oopfEval runs JS inside the embed frame, returns the by-value string.
func (f *Flow) oopfEval(ctx context.Context, expr string) (string, error) {
	client, err := f.oopfSocket(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = client.Close() }()
	raw, err := client.Call(ctx, "Runtime.evaluate", map[string]any{
		"expression": expr, "returnByValue": true,
	}, "")
	if err != nil {
		return "", err
	}
	var r struct {
		Result struct {
			Value any `json:"value"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return "", err
	}
	return fmt.Sprint(r.Result.Value), nil
}

// oopfTextNow returns the embed frame's current body text.
func (f *Flow) oopfTextNow(ctx context.Context, s *cdp.Session) string {
	_ = s
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	v, err := f.oopfEval(dctx, "document.body?document.body.innerText.slice(0,2000):''")
	if err != nil {
		return ""
	}
	return v
}

// oopfWait polls the embed frame until any needle appears.
func (f *Flow) oopfWait(ctx context.Context, s *cdp.Session, timeout time.Duration, needles ...string) error {
	_ = s
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if t := f.oopfTextNow(ctx, s); t != "" {
			for _, n := range needles {
				if strings.Contains(t, n) {
					return nil
				}
			}
		}
		time.Sleep(2 * time.Second)
	}
	return fmt.Errorf("oopf wait %q expired", needles)
}

// oopfClick clicks a button by exact visible text, trying each surface
// in order (verified live 2026-10-21 — the button is SOMETIMES in the
// OOPIF, sometimes top-doc; never assume):
//  1. In-OOPIF el.click() (embed frame's own socket). Primary: Meta's
//     Relay forms advance on in-frame event context; viewport CDP clicks
//     land but don't submit (verified: Save never submitted).
//  2. Viewport fallback: ClickBillingFrame (in-frame coords via isolated
//     world + iframe offset, HumanClick). Backup when the OOPIF socket
//     is unreachable but the frame tree resolves.
//  3. Top-doc fallback: ClickText. Last resort for markers rendered
//     top-side (mock + some live states).
// Single action per attempt, no scroll, no refresh, no loops.
func (f *Flow) oopfClick(ctx context.Context, s *cdp.Session, label string) error {
	dctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	v, err := f.oopfEval(dctx, "(function(label){"+
		"var els=Array.from(document.querySelectorAll('button,div[role=button],[role=button],div[aria-label]'));"+
		"for(var i=0;i<els.length;i++){if(((els[i].innerText||'').trim())===label){els[i].click();return 'clicked:'+label}}"+
		// X-close buttons are icon-only divs (aria-label=Close, zero text,
		// verified live: business-name dialog X is div[aria-label=Close]
		// 36x36, no <button>). Match visible aria-labels too.
		"for(var i=0;i<els.length;i++){var al=(els[i].getAttribute('aria-label')||'');"+
		"if(al&&al.toLowerCase()===label.toLowerCase()){var r=els[i].getBoundingClientRect();"+
		"if(r.width>2&&r.height>2){els[i].click();return 'clicked:'+label}}}"+
		"return 'NONE';})("+quoteJS(label)+")")
	if err == nil && v == "clicked:"+label {
		return nil
	}
	f.log("billing: oopf el.click missed %q (%v), viewport fallback", label, err)
	if err := ClickBillingFrame(ctx, s, label); err == nil {
		return nil
	} else {
		f.log("billing: viewport fallback missed %q (%v), top-doc fallback", label, err)
	}
	return ClickText(ctx, s, label, "button", "contains")
}

// oopfFill fills an input matched by placeholder/name/label text, trying
// the OOPIF first then top-doc (same sometimes-iframe rule as oopfClick).
// NEVER fills ZIP (backend rejects with ZIP set; verified 2026-10-20) —
// callers simply never pass it.
func (f *Flow) oopfFill(ctx context.Context, s *cdp.Session, holder, val string) error {
	dctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	expr := "(function(ph,val){" +
		"var ins=Array.from(document.querySelectorAll('input'));" +
		"for(var i=0;i<ins.length;i++){" +
		"var p=((ins[i].getAttribute('placeholder')||'')+' '+(ins[i].getAttribute('name')||'')+' '+((ins[i].labels&&ins[i].labels[0]?ins[i].labels[0].innerText:''))).toLowerCase();" +
		"if(p.indexOf(ph.toLowerCase())>=0){" +
		"ins[i].focus();" +
		"var setter=Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype,'value').set;" +
		"setter.call(ins[i],val);" +
		"['input','change'].forEach(function(ev){try{ins[i].dispatchEvent(new Event(ev,{bubbles:true}));}catch(e){}});" +
		"return 'filled:'+ph;}}" +
		"return 'NOTFOUND:'+ph;})(" + quoteJS(holder) + "," + quoteJS(val) + ")"
	if v, err := f.oopfEval(dctx, expr); err == nil && v == "filled:"+holder {
		return nil
	} else {
		f.log("billing: oopf fill missed %q (%v), top-doc fallback", holder, err)
	}
	return typeTopHolder(ctx, s, holder, val)
}

// quoteJS renders a Go string as a JS string literal.
func quoteJS(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

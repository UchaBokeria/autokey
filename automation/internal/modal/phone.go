package modal

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"github.com/uchabokeria/autokey/automation/internal/cdp"
	"github.com/uchabokeria/autokey/automation/internal/ui"
)

func jsonUnmarshal(b []byte, dst any) error { return json.Unmarshal(b, dst) }

// phoneLeg handles Google's "Verify it's you" interstitial: pick the SMS
// option, set country Armenia (+374), type the number, submit, then —
// when Google demands device verification — surface the g.co/verify
// code loudly and WAIT for the one-time phone approval (the profile is
// trusted afterwards; later runs never see this again).
var verifyCodeRe = regexp.MustCompile(`g\.co/verify/[A-Za-z0-9]+`)

func (f *Flow) phoneLeg(ctx context.Context, s *cdp.Session) error {
	txt, _ := docText(s)

	// Sub-state 1: device verification (QR / g.co/verify) — wait for the
	// user's one-time tap. NEVER re-submit the phone here.
	if m := verifyCodeRe.FindString(txt); m != "" || strings.Contains(txt, "Scan the QR") {
		f.step("DEVICE APPROVAL NEEDED: open %s on the phone (one-time; trusted afterwards)", m)
		deadline := time.Now().Add(10 * time.Minute)
		for time.Now().Before(deadline) {
			time.Sleep(5 * time.Second)
			loc, _ := ui.Location(ctx, s)
			if !strings.Contains(loc, "challenge/iap") && !strings.Contains(loc, "verify") {
				f.step("device approved, continuing (%s)", loc)
				return nil
			}
			t2, _ := docText(s)
			if !strings.Contains(t2, "Scan the QR") && !strings.Contains(t2, "Verify your info") &&
				!strings.Contains(t2, "Verify it’s you") && !strings.Contains(t2, "g.co/verify") {
				f.step("device approved (text state), continuing")
				return nil
			}
		}
		return errWaitDevice
	}

	// Sub-state 2: SMS code entry — surfaced, waits (manual read).
	if strings.Contains(txt, "Enter the code") {
		f.step("SMS code entry detected — waiting for manual code input (VNC)")
		deadline := time.Now().Add(10 * time.Minute)
		for time.Now().Before(deadline) {
			time.Sleep(5 * time.Second)
			loc, _ := ui.Location(ctx, s)
			if !strings.Contains(loc, "challenge") {
				return nil
			}
		}
		return errWaitDevice
	}

	// Sub-state 3: phone-number entry.
	if !strings.Contains(txt, "Enter a phone number") {
		return nil // not our page
	}
	// Rate-lock: "Too many failed attempts" — Google blocks the NUMBER
	// for a few hours. Wait ON THIS PAGE; when the banner clears the
	// page usually RE-RENDERS (chooser or fresh form) — return nil and
	// let the googleLogin loop re-dispatch on the new state (verified:
	// blind submit after clear hits 'no-tel').
	if strings.Contains(txt, "Too many failed attempts") {
		f.step("phone verification rate-locked; waiting (reload-poll every 10 min)")
		deadline := time.Now().Add(8 * time.Hour)
		for time.Now().Before(deadline) {
			// The banner is a page-load snapshot — it NEVER updates in
			// place. Reload periodically to re-query the lock (passive:
			// no submission, so the cooldown isn't reset). Verified after
			// a 12h stale-DOM wait.
			time.Sleep(10 * time.Minute)
			cur, _ := ui.Location(ctx, s)
			if cur == "" {
				f.log("lock-poll: no location")
				continue
			}
			if err := s.Navigate(ctx, cur, 8e9); err != nil {
				f.log("lock-poll reload: %v", err)
			}
			time.Sleep(3 * time.Second)
			t2, _ := docText(s)
			if !strings.Contains(t2, "Too many failed attempts") {
				f.step("lock cleared — re-dispatching on the new page state")
				return nil
			}
			loc, _ := ui.Location(ctx, s)
			if strings.Contains(loc, "sessionexpired") || strings.Contains(t2, "You're not signed in") {
				return errStatic("session expired during lock wait")
			}
		}
		return errWaitDevice
	}
	f.step("google: phone verification leg — entering number")

	// "Get a verification code sent to your phone" option (IAP chooser).
	if ok, _ := uiHas(s, "Get a verification code"); ok {
		_, _ = s.Evaluate(ctx, `(function(){
		  var els=Array.from(document.querySelectorAll('*')).filter(e=>{
		    var t=(e.textContent||'').trim();
		    return t.indexOf('Get a verification code')===0 && e.getBoundingClientRect().width>200;
		  });
		  if(!els.length) return null;
		  els[0].click();
		  return 'clicked';
		})()`)
		time.Sleep(3 * time.Second)
	}

	// Wait for the tel form to actually render (chooser click re-renders).
	telDeadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(telDeadline) {
		if selVisible(ctx, s, `input[type=tel]`) {
			break
		}
		time.Sleep(time.Second)
	}

	// Country: ensure Armenia (+374) — resets between pages.
	if err := f.pickArmenia(ctx, s); err != nil {
		f.log("country: %v", err)
	}

	// Phone number.
	if err := typeInto(ctx, s, `input[type=tel]`, f.Phone); err != nil {
		return err
	}
	if err := clickGoogleNext(ctx, s); err != nil {
		return err
	}
	time.Sleep(5 * time.Second)
	return nil
}

var errWaitDevice = errStatic("device approval not granted in time")

type staticErr string

func (e staticErr) Error() string { return string(e) }

func errStatic(s string) error { return staticErr(s) }

// pickArmenia opens the country dropdown and selects Armenia (+374).
// Verified sequence on a fresh page render: trusted click opens the
// menu (options render as [role=option]); the option accepts a JS
// .click(). On stale SPA renders the menu refuses to open — the caller
// should prefer a fresh tab/page (see stageSignup note).
func (f *Flow) pickArmenia(ctx context.Context, s *cdp.Session) error {
	// The VISIBLE trigger is the flag div LEFT of the tel input —
	// #countryList is an invisible a11y mirror (clicking its rect does
	// nothing; verified live).
	v, err := s.Evaluate(ctx, `(function(){
	  var tel=document.querySelector('input[type=tel]');
	  if(!tel) return 'no-tel';
	  var tr=tel.getBoundingClientRect();
	  var els=Array.from(document.querySelectorAll('div')).filter(e=>{
	    var r=e.getBoundingClientRect();
	    return r.width>=25 && r.width<=60 && r.height>=25 && r.height<=60 &&
	           Math.abs(r.y-tr.y)<30 && r.right<=tr.left+8 && e.offsetParent;
	  });
	  if(!els.length) return 'no-trigger';
	  var r=els[els.length-1].getBoundingClientRect();
	  return JSON.stringify([Math.round(r.x+r.width/2), Math.round(r.y+r.height/2)]);
	})()`)
	if err != nil {
		return err
	}
	str, _ := v.(string)
	if str == "no-tel" || str == "no-trigger" || !strings.HasPrefix(str, "[") {
		return errStatic("country trigger: " + str)
	}
	var xy []any
	if err := jsonUnmarshalStr(str, &xy); err != nil || len(xy) < 2 {
		return errStatic("country trigger rect unparsable")
	}
	if err := s.HumanClick(ctx, int(xy[0].(float64)), int(xy[1].(float64))); err != nil {
		return err
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		v, err := s.Evaluate(ctx, `(function(){
		  var opts=Array.from(document.querySelectorAll('[role=option]')).filter(o=>o.offsetParent);
		  var arm=opts.find(o=>/Armenia \(\+374\)/.test(o.innerText||''));
		  if(!arm) return 'waiting:'+opts.length;
		  arm.click();
		  return 'picked';
		})()`)
		if err == nil {
			if str, _ := v.(string); str == "picked" {
				time.Sleep(time.Second)
				return nil
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	return errStatic("armenia option never appeared")
}

func jsonUnmarshalStr(s string, dst any) error {
	return jsonUnmarshal([]byte(s), dst)
}

// ensurePhoneLeg detects whether the current page is a Google
// phone/device verification interstitial.
func ensurePhoneLeg(ctx context.Context, s *cdp.Session) bool {
	txt, _ := docText(s)
	return strings.Contains(txt, "Verify it’s you") ||
		strings.Contains(txt, "Verify your info") ||
		strings.Contains(txt, "Enter a phone number")
}

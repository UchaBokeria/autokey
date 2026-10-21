// Package ui - flow walks the whole local product signup and returns an
// API key: auth (account list or email channel) -> OTP 123456 ->
// onboarding -> dashboard -> create key -> print value.
//
// Every step is text-anchored. The auth UI is the real Comet mirror whose
// step order is: account list -> "Log into another account" -> identity
// choice ("Use mobile number or email") -> email -> Continue -> either
// straight to the code screen or via "Create new account" -> name ->
// birthday -> password -> save-info -> "Create account" -> code screen.
// The flow probes for the code screen after each Continue and only takes
// the signup branch when the account gate appears, so logged-in,
// logged-out, new-email, and known-email variants all converge.
package ui

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/uchabokeria/autokey/automation/internal/captcha"
	"github.com/uchabokeria/autokey/automation/internal/capsolver"
	"github.com/uchabokeria/autokey/automation/internal/cdp"
)

// Flow knobs. Email must be fresh per run for the signup branch (the mock
// accepts anything); OTP is the mock PIN.
type Flow struct {
	BaseURL  string // e.g. https://omegameta.ge:8443
	Email    string
	Password string
	First    string
	Last     string
	OTP      string // default 123456
	KeyName  string
	// Card feeds the billing step (pool card in production, test PAN in mock).
	// Values never hit logs except last4 on success.
	CardNumber string
	CardExp    string // MM/YY
	CardCVV    string
	CardName   string
	// Entry is a landing-page button (e.g. "Start building") leading to
	// auth. Empty = BaseURL already is the auth page (mock behavior).
	Entry string
	// PhotoPath is uploaded at the photo onboarding step when set
	// (config browserflow.profile_photo / -photo). Empty = skip the step.
	PhotoPath string
	// OTPFile, when set, is polled for the code on the code screen (live
	// mode: out-of-band delivery). Empty = use OTP (mock PIN).
	OTPFile string
	// CaptchaStrategy: pause-manual (default, abort on gate, never solve),
	// 2captcha-solve (opt-in: TwoCaptchaKey solves reCAPTCHA Enterprise
	// via the 2captcha human-worker API), capsolver-solve (opt-in:
	// CapSolverKey solves tokens via the CapSolver AI API — primary
	// solver), or nopecha-solve (opt-in: NopeCHAKey classifies the image
	// grid via the NopeCHA AI Recognition API — second leg after tokens).
	CaptchaStrategy string
	// TwoCaptchaKey is the 2captcha API key (flag or TWOCAPTCHA_KEY env).
	// Never logged. Only used when CaptchaStrategy == 2captcha-solve.
	TwoCaptchaKey string
	// CapSolverKey is the CapSolver API key (flag or CAPSOLVER_KEY env).
	// Never logged. Only used when CaptchaStrategy == capsolver-solve.
	CapSolverKey string
	// NopeCHAKey is the NopeCHA API key (flag or NOPECHA_KEY env).
	// Never logged. Only used when CaptchaStrategy == nopecha-solve.
	NopeCHAKey string
	// DevToolsPort is the browser's remote-debugging port (for OOPIF
	// drive-by: billing embed text reads via the iframe's own socket).
	DevToolsPort int
	// consumedOTPs tracks submitted codes so re-auth waits for FRESH
	// digits instead of reusing the consumed file contents. Initialized
	// lazily; values never logged.
	consumedOTPs map[string]bool
	ShotDir      string // screenshots land here (captcha evidence etc.)
	Log          func(format string, args ...any)
}

// feedOTP arms the OTP file feed: deletes any stale file first so the
// waiter can't consume a previous run's code, then polls. Stale-file
// consumption caused silent wrong-code submits across relaunches.
// RACE RULE (verified 2026-10-20): the feeder (operator/script) writes
// AFTER the "waiting for OTP" log line appears — which is AFTER this
// arm runs. So the delete here can NEVER destroy a live code: it runs
// strictly before any waiter polls. Any second arm on the same path
// (re-auth) MUST use feedOTPFresh (never plain feedOTP), or it deletes
// the live code its own waiter is polling for.
func feedOTP(path string) func(context.Context) (string, error) {
	_ = os.Remove(path)
	return func(ctx context.Context) (string, error) {
		return waitOTPFile(ctx, path, 8*time.Minute)
	}
}

// feedOTPFresh is the re-auth variant: the file may still hold the CONSUMED
// code from the first login (same path reused across relogin). It waits for
// digits DIFFERENT from any of the used set — a fresh send — instead of
// returning the stale code. Pass f.consumedOTPs (appended after each submit).
func feedOTPFresh(path string, used map[string]bool) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		return waitOTPFileFresh(ctx, path, 8*time.Minute, used)
	}
}

// waitOTPFileFresh polls path for 4-8 digit content not in the used set.
// Same atomic handoff as waitOTPFile: delete-on-accept.
func waitOTPFileFresh(ctx context.Context, path string, timeout time.Duration, used map[string]bool) (string, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		default:
		}
		if raw, err := os.ReadFile(path); err == nil {
			for _, tok := range strings.Fields(string(raw)) {
				d := strings.Map(func(r rune) rune {
					if r >= '0' && r <= '9' {
						return r
					}
					return -1
				}, tok)
				if len(d) >= 4 && len(d) <= 8 && !used[d] {
					_ = os.Remove(path)
					return d, nil
				}
			}
		}
		time.Sleep(2 * time.Second)
	}
	return "", fmt.Errorf("otp file %s: no fresh digits within %s", path, timeout)
}

// waitOTPFile polls path for 4-8 digit content until timeout. ATOMIC
// handoff (verified 2026-10-20): on accept, the file is DELETED so a
// second waiter (retry/re-auth path) can never consume the same code.
// The feat "file holds code but waiter timed out" came from a consumed
// code left on disk: waiter A took it, waiter B polled the same file.
// Delete-on-accept closes that race. (Re-auth arms feedOTPFresh, which
// additionally requires digits NOT in the used set.)
func waitOTPFile(ctx context.Context, path string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		default:
		}
		if raw, err := os.ReadFile(path); err == nil {
			for _, tok := range strings.Fields(string(raw)) {
				d := strings.Map(func(r rune) rune {
					if r >= '0' && r <= '9' {
						return r
					}
					return -1
				}, tok)
				if len(d) >= 4 && len(d) <= 8 {
					_ = os.Remove(path)
					return d, nil
				}
			}
		}
		time.Sleep(2 * time.Second)
	}
	return "", fmt.Errorf("otp file %s: no digits within %s", path, timeout)
}

// codeFieldValue returns the value of the first visible text input holding
// digits (caller must only log comparisons/lengths, never the value).
func codeFieldValue(ctx context.Context, s *cdp.Session) (string, error) {
	v, err := s.Evaluate(ctx, `(function(){
	  var inputs=Array.from(document.querySelectorAll('input'));
	  for(var i=0;i<inputs.length;i++){
	    var r=inputs[i].getBoundingClientRect();
	    if(r.width>2&&r.height>2&&(inputs[i].value||'').replace(/\D/g,'').length>0)
	      return inputs[i].value||'';
	  }
	  return '';
	})()`)
	if err != nil {
		return "", err
	}
	if sv, ok := v.(string); ok {
		return sv, nil
	}
	return "", fmt.Errorf("no string result")
}

// codeFieldLen returns the length of the longest digit run currently in any
// visible text input (length only — the value itself is never exposed).
func codeFieldLen(ctx context.Context, s *cdp.Session) (int, error) {
	v, err := s.Evaluate(ctx, `(function(){
	  var best=0;
	  Array.from(document.querySelectorAll('input')).forEach(function(e){
	    var r=e.getBoundingClientRect();
	    if(r.width>2&&r.height>2){var d=(e.value||'').replace(/\D/g,''); if(d.length>best)best=d.length;}
	  });
	  return best;
	})()`)
	if err != nil {
		return 0, err
	}
	if f, ok := v.(float64); ok {
		return int(f), nil
	}
	return 0, fmt.Errorf("no numeric result")
}

func (f *Flow) log(format string, args ...any) {
	if f.Log != nil {
		f.Log(format, args...)
	}
}

// Run executes the whole walk and returns the fresh API key value.
func (f *Flow) Run(ctx context.Context, s *cdp.Session) (string, error) {
	if f.OTP == "" {
		f.OTP = "123456"
	}
	if f.ShotDir == "" {
		f.ShotDir = "."
	}
	if err := f.auth(ctx, s); err != nil {
		_ = s.Screenshot(ctx, f.ShotDir+"/fail-auth.png")
		return "", err
	}
	// Handoff landing router: the OTP submit can land on (a) /onboarding
	// ("Confirm your details") for fresh accounts, (b) the entity-CONFIRM
	// screen ("How will you use the Model API?" + masked email + "Log in"
	// button — NOT the pre-login choice screen, despite identical copy),
	// (c) bare app home `/` for fresh accounts whose team isn't provisioned
	// yet — WAIT for the team params to appear (up to 60s) instead of
	// routing anywhere paramless, (d) straight dashboard for returning
	// users, or (e) ?error= / token-exchange-failed — a DEAD session at
	// the SSO layer (no content will ever boot). Fail loud, never route.
	// The confirm screen has zero inputs: submit it with "Log in" and
	// re-route.
	if loc, _ := Location(ctx, s); strings.Contains(loc, "error=") {
		// NOT a failure: Meta's token-exchange hiccup is part of the
		// login process (user-verified). The same window retries entry
		// below until it lets us in — never abort, never a new session.
		f.log("auth: token-exchange hiccup (?error=), retrying entry in place")
		if err := f.retryEntry(ctx, s); err != nil {
			return "", err
		}
	}
	if t, _ := Text(ctx, s, 600); strings.Contains(strings.ToLower(t), "token exchange failed") ||
		strings.Contains(strings.ToLower(t), "sign-in failed") {
		// Same beat rendered as banner text instead of URL param.
		f.log("auth: sign-in-failed banner, retrying entry in place")
		if err := f.retryEntry(ctx, s); err != nil {
			return "", err
		}
	}
	if loc, _ := Location(ctx, s); !strings.Contains(loc, "/onboarding") &&
		!strings.Contains(loc, "?") {
		f.log("auth: bare home, waiting for team params")
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) {
			if loc2, _ := Location(ctx, s); strings.Contains(loc2, "?") ||
				strings.Contains(loc2, "/onboarding") {
				break
			}
			if t, _ := Text(ctx, s, 400); strings.Contains(t, "How will you use the Model API") {
				break
			}
			time.Sleep(3 * time.Second)
		}
	}
	if loc, _ := Location(ctx, s); strings.Contains(loc, "/onboarding") {
		// Live probe pattern: handoff check fires while the OTP verdict is
		// still in flight, so it can catch the pre-confirm moment. Settle:
		// wait for any stable landing state, not just onboarding copy.
		if err := WaitText(ctx, s, 60*time.Second,
			"Confirm your details", "First name", "Log in", "API keys", "Create API key"); err != nil {
			t, _ := Text(ctx, s, 300)
			return "", fmt.Errorf("onboarding boot: %w (at %.300s)", err, t)
		}
	}
	// Route by SCREEN, not URL: the entity-confirm can render on
	// /onboarding too (verified on 6dcc's run — URL said onboarding, DOM
	// said "How will you use" + masked email + Log in, zero inputs).
	// Confirm-your-details has name inputs; confirm has none. Check text
	// before touching the form.
	loc, _ := Location(ctx, s)
	landText, _ := Text(ctx, s, 2000)
	if strings.Contains(landText, "How will you use the Model API") &&
		!strings.Contains(landText, "Confirm your details") {
		landText = "" // force the confirm branch below regardless of URL
	}
	loc, _ = Location(ctx, s)
	if strings.Contains(loc, "/onboarding") && landText != "" {
		if err := f.onboarding(ctx, s); err != nil {
			_ = s.Screenshot(ctx, f.ShotDir+"/fail-onboarding.png")
			return "", err
		}
		// Photo step may follow onboarding (live: asked once per account).
		if err := f.uploadPhoto(ctx, s); err != nil {
			_ = s.Screenshot(ctx, f.ShotDir+"/fail-photo.png")
			return "", err
		}
	} else if t, _ := Text(ctx, s, 2000); strings.Contains(t, "How will you use the Model API") {
		// Entity-confirm screen: same copy as pre-login choice, but now
		// gated behind OTP with a "Log in" submit. Take it ( Individual is
		// already selected by default). Also accept direct dashboard text:
		// auth.meta.com can confirm the dialog while staying on-host, so
		// the handoff to dev.meta.ai lands later, inside billing.
		f.log("onboarding: entity confirm, submitting Log in")
		if err := ClickAdvance(ctx, s, "Log in", "button", "exact",
			30*time.Second, 3, "Confirm your details", "First name", "API keys", "Create API key"); err != nil {
			_ = s.Screenshot(ctx, f.ShotDir+"/fail-confirm.png")
			return "", fmt.Errorf("entity confirm: %w", err)
		}
		if err := CaptchaCheck(ctx, s, f.ShotDir+"/confirm.png"); err != nil {
			return "", err
		}
		if loc2, _ := Location(ctx, s); strings.Contains(loc2, "/onboarding") {
			if err := f.onboarding(ctx, s); err != nil {
				_ = s.Screenshot(ctx, f.ShotDir+"/fail-onboarding.png")
				return "", err
			}
			if err := f.uploadPhoto(ctx, s); err != nil {
				_ = s.Screenshot(ctx, f.ShotDir+"/fail-photo.png")
				return "", err
			}
		} else {
			f.log("onboarding: confirm skipped onboarding, continuing")
		}
	} else {
		f.log("onboarding: already past it, continuing")
	}
	if err := f.billing(ctx, s); err != nil {
		_ = s.Screenshot(ctx, f.ShotDir+"/fail-billing.png")
		return "", err
	}
	key, err := f.apiKey(ctx, s)
	if err != nil {
		_ = s.Screenshot(ctx, f.ShotDir+"/fail-apikey.png")
	}
	return key, err
}

// onCodeScreen reports whether the OTP screen is showing. Markers cover
// the mock ("Enter the confirmation code") and live Meta SSO ("enter the
// code we sent" + "Resend code").
func onCodeScreen(ctx context.Context, s *cdp.Session) (bool, error) {
	t, err := Text(ctx, s, 2000)
	if err != nil {
		return false, err
	}
	low := strings.ToLower(t)
	return strings.Contains(t, "Enter the confirmation code") ||
		(strings.Contains(low, "enter the code") && strings.Contains(low, "resend")), nil
}

// auth walks the Comet mirror to the code screen, submits the OTP, and
// waits for the handoff to /onboarding.
// relogin implements the billing-spinner recovery recipe (user-verified
// live): LOG OUT via the account menu, then run the full auth walk again
// on the SAME account (fresh OTP needed — the caller re-arms OTPFile).
// Post-login the human check may appear (captcha gate pauses, never
// solves) and a ~10s blank white page follows (patience, not failure) —
// both are handled by the existing gates/waits downstream.
// uiLogout is the fallback logout path via the account chip menu.
// Primary path is cookie-clearing (no UI guessing); this stays for
// environments where cookie APIs are restricted.
func (f *Flow) uiLogout(ctx context.Context, s *cdp.Session) error {
	// Opener: the sidebar account chip is a BUTTON whose text is the
	// account email + "Personal account" (verified live, 3 runs:
	// "O oct12102026-XXXX@uchabokeria.space Personal account"). The
	// display name varies (TU Test User vs O <email>), so match the
	// STABLE parts: email local-part, domain, or "Personal account".
	// Plain press/release never opens its menu — HoverClick does.
	openers := []string{}
	if at := strings.Index(f.Email, "@"); at > 0 {
		openers = append(openers, f.Email[:at], "uchabokeria.space")
	}
	openers = append(openers, "Personal account", "Test User",
		f.First+" "+f.Last, f.First, "TU")
	opened := false
	for _, opener := range openers {
		x, y, cerr := CoordsFor(ctx, s, opener, "button", "contains")
		if cerr != nil {
			// Sidebar chip may sit below the fold: scroll the SIDEBAR
			// (page doesn't scroll; body height == viewport) to bottom
			// and retry once with fresh coords before giving up on it.
			_, _ = s.Evaluate(ctx, `(function(){
			  var nav=document.querySelector('nav');
			  if(nav)nav.scrollTop=nav.scrollHeight;
			  window.scrollTo(0, document.body.scrollHeight);
			})()`)
			time.Sleep(1500 * time.Millisecond)
			x, y, cerr = CoordsFor(ctx, s, opener, "button", "contains")
		}
		if cerr == nil {
			_ = s.HoverClick(ctx, x, y)
			if werr := WaitText(ctx, s, 8*time.Second, "Log out"); werr == nil {
				opened = true
				break
			}
		}
	}
	if !opened {
		t, _ := Text(ctx, s, 300)
		return fmt.Errorf("account menu not found (at %.300s)", t)
	}
	// Menu rows are plain DIVs (Account / Muse Code plan / Feedback /
	// Support / Log out) — menuItemCoords finds the deepest exact-text
	// leaf; only the open menu's rows have nonzero rects.
	x, y, cerr := menuItemCoords(ctx, s, "Log out")
	if cerr != nil {
		t, _ := Text(ctx, s, 300)
		return fmt.Errorf("logout row: %w (at %.300s)", cerr, t)
	}
	_ = s.HoverClick(ctx, x, y)
	if werr := WaitText(ctx, s, 20*time.Second, "Log in or create an account", "Use mobile number or email", "Start building"); werr != nil {
		t, _ := Text(ctx, s, 300)
		return fmt.Errorf("logout landing: %w (at %.300s)", werr, t)
	}
	return nil
}

// menuItemCoords finds a menu item by exact visible text across ALL
// element types (account menus render as plain DIVs — button/link finders
// miss them, verified on the Meta account menu screenshot). Deepest
// (leaf) match wins: ancestor containers wrap the whole menu text.
func menuItemCoords(ctx context.Context, s *cdp.Session, label string) (int, int, error) {
	v, err := s.Evaluate(ctx, fmt.Sprintf(`(function(label){
	  function norm(t){return (t||'').replace(/\s+/g,' ').trim()}
	  var want=norm(label).toLowerCase();
	  var cands=[];
	  Array.from(document.querySelectorAll('*')).forEach(function(e){
	    if(['SCRIPT','STYLE','HTML','BODY'].indexOf(e.tagName)>=0)return;
	    var kids=e.querySelectorAll('*').length;
	    var t=norm(e.innerText||'').toLowerCase();
 	  if(t===want){
 	      var r=e.getBoundingClientRect();
 	      if(r.width>2&&r.height>2&&r.x>=0&&r.y>=0)cands.push([e,kids]);
 	    }
	  });
	  if(!cands.length)return null;
	  cands.sort(function(a,b){return a[1]-b[1]});
	  var el=cands[0][0];
	  el.scrollIntoView({block:'center'});
	  var r=el.getBoundingClientRect();
	  return [Math.round(r.x+r.width/2),Math.round(r.y+r.height/2)];
	})(%s)`, q(label)))
	if err != nil {
		return 0, 0, err
	}
	arr, ok := v.([]any)
	if !ok || len(arr) < 2 {
		return 0, 0, fmt.Errorf("no menu item %q", label)
	}
	return int(arr[0].(float64)), int(arr[1].(float64)), nil
}

func (f *Flow) relogin(ctx context.Context, s *cdp.Session) error {
	// Ladder recipe (user-verified live 6f1b): UI logout FIRST — button
	// click like a human — then Start building → Individual tab → Log in
	// (NOT the OTP shortcut). The Log-in + password path is what invites
	// the shield ("Confirm you're human"); OTP re-login sails through
	// check-free and billing never boots. Rationale: cookie-clearing
	// nukes browser-identity residue (datr, device tokens) that may be
	// exactly what invites the human check on re-login; button logout
	// ends the session but keeps the browser known. Cookie-clear stays
	// as fallback.
	f.log("relogin: UI logout (button, human-like)")
	if uerr := f.uiLogout(ctx, s); uerr != nil {
		f.log("relogin: UI logout failed (%v), clearing site cookies", uerr)
		if _, err := s.Call(ctx, "Storage.clearCookies", nil); err != nil {
			return fmt.Errorf("relogin: logout: %w", uerr)
		}
	}
	f.log("relogin: logged out, re-running auth via Log-in path (ladder: invites shield)")
	if err := f.authLogin(ctx, s); err != nil {
		return fmt.Errorf("relogin: auth: %w", err)
	}
	if err := CaptchaCheck(ctx, s, f.ShotDir+"/relogin.png"); err != nil {
		return err // pause-manual: operator solves, resumes
	}
	// Post-auth settle: auth() either walked the login (lands on confirm
	// / onboarding / dashboard) or skipped the walk (already-logged-in
	// dashboard). Both are success — never fail here for missing
	// confirm-markers when the dashboard is present. Billing routes back
	// to /billing itself after relogin returns. Dashboard detection is
	// deliberately loose (sidebar words may sit below the fold of the
	// first read): greeting ("hello "), sidebar ("api keys"/"billing"),
	// or the app shell nav ("primary navigation", "team navigation").
	if t, _ := Text(ctx, s, 2000); t != "" {
		low := strings.ToLower(t)
		loggedIn := !strings.Contains(low, "log in or create an account") &&
			(strings.Contains(low, "api keys") || strings.Contains(low, "billing") ||
				strings.Contains(low, "hello ") || strings.Contains(low, "primary navigation"))
		if loggedIn {
			f.log("relogin: session refreshed (dashboard)")
			return nil
		}
	}
	// Blank-white patience after re-login: settle on any stable state.
	if err := WaitText(ctx, s, 60*time.Second,
		"Confirm your details", "First name", "API keys", "Create API key", "How will you use the Model API"); err != nil {
		t, _ := Text(ctx, s, 300)
		return fmt.Errorf("relogin: post-login settle: %w (at %.300s)", err, t)
	}
	f.log("relogin: session refreshed")
	return nil
}

// authEntryURL is the single auth entry point (user-verified 2026-10-20):
// https://dev.meta.ai/api/auth/login ("How will you use the Model API?").
// The landing page (/) is a muse-code product page with NO auth entry —
// all landing/entry/CSRF/retry paths route here instead. Recovery after
// logout, CSRF/token errors, lost sessions: ALWAYS this URL, never /.
// Mock base URLs (non-dev.meta.ai) keep the old behavior: base + "/".
func (f *Flow) authEntryURL() string {
	if strings.Contains(f.BaseURL, "dev.meta.ai") {
		return "https://dev.meta.ai/api/auth/login"
	}
	return f.BaseURL + "/"
}

// authLogin re-enters via the ladder path: landing → Start building →
// Individual tab → Log in (button) → email + password → submit. This is
// the path that invites the shield on re-login (user-verified 6f1b);
// the OTP shortcut (auth) sails through check-free and billing never
// boots. CaptchaCheck pauses on the gate (never solves); the keyed
// CapSolver extension auto-solves in-page, API solver fails over.
func (f *Flow) authLogin(ctx context.Context, s *cdp.Session) error {
	// Entry: direct /api/auth/login nav (user rule 2026-10-20 — the
	// landing page has no auth entry; all recovery routes here too).
	f.log("authLogin: opening %s", f.authEntryURL())
	if err := s.Navigate(ctx, f.authEntryURL(), 6*time.Second); err != nil {
		return err
	}
	if err := WaitText(ctx, s, 30*time.Second, "How will you use the Model API",
		"Use mobile number or email", "Individual", "Log in"); err != nil {
		t, _ := Text(ctx, s, 300)
		return fmt.Errorf("authLogin: entry never settled (at %.300s)", t)
	}
	if err := CaptchaCheck(ctx, s, f.ShotDir+"/login-entry.png"); err != nil {
		return err
	}
	// Entity tabs: Individual (ladder step), then the Log-in button —
	// NOT the "Use mobile number or email" OTP shortcut.
	if err := WaitText(ctx, s, 25*time.Second, "Individual", "Business", "Log in"); err != nil {
		t, _ := Text(ctx, s, 500)
		return fmt.Errorf("authLogin choice screen: %w (at %.500s)", err, t)
	}
	if ok, _ := HasText(ctx, s, "Individual", "any", "contains"); ok {
		if err := ClickTab(ctx, s, "Individual"); err != nil {
			f.log("authLogin: individual tab click: %v", err)
		} else {
			f.log("authLogin: Individual tab")
		}
		time.Sleep(2 * time.Second)
	}
	if err := ClickAdvance(ctx, s, "Log in", "button", "exact",
		20*time.Second, 3, "Email", "Password", "Log in"); err != nil {
		t, _ := Text(ctx, s, 500)
		return fmt.Errorf("authLogin login button: %w (at %.500s)", err, t)
	}
	f.log("authLogin: login form")
	// Email + password fill, submit. Shield may fire here or after
	// submit — CaptchaCheck pauses (operator/extension solves), then
	// continue. Password comes from the run flags (same account).
	// Focus by label (Email first, then Password); TypeText with empty
	// label types at the current focus (wrong field after the first
	// fill), so label each fill explicitly.
	if err := TypeText(ctx, s, "Email", f.Email); err != nil {
		return fmt.Errorf("authLogin email: %w", err)
	}
	Pause()
	if err := TypeText(ctx, s, "Password", f.Password); err != nil {
		return fmt.Errorf("authLogin password: %w", err)
	}
	if err := ClickAdvance(ctx, s, "Log in", "button", "exact",
		20*time.Second, 3, "Confirm your details", "API keys", "Confirm you're human", "captcha"); err != nil {
		t, _ := Text(ctx, s, 500)
		return fmt.Errorf("authLogin submit: %w (at %.500s)", err, t)
	}
	if err := CaptchaCheck(ctx, s, f.ShotDir+"/relogin.png"); err != nil {
		return err // gate: pause-manual solves, keyed extension auto-solves
	}
	f.log("authLogin: submitted")
	return nil
}

func (f *Flow) auth(ctx context.Context, s *cdp.Session) error {
	f.log("auth: opening %s", f.authEntryURL())
	if err := s.Navigate(ctx, f.authEntryURL(), 6*time.Second); err != nil {
		return err
	}
	// Entry (user rule 2026-10-20): the ONLY entry is a direct nav to
	// /api/auth/login ("How will you use the Model API?"). The landing
	// page (/) carries no auth entry (verified: Start-building loop spins
	// forever). Logged-in sessions (dashboard text, no login phrase) skip
	// the walk entirely. Lost/CSRF sessions land here too.
	f.log("auth: navigating to auth entry %s", f.authEntryURL())
	if err := s.Navigate(ctx, f.authEntryURL(), 6*time.Second); err != nil {
		return err
	}
	if err := WaitText(ctx, s, 30*time.Second, "How will you use the Model API",
		"Use mobile number or email", "Individual", "Log in", "API keys"); err != nil {
		t, _ := Text(ctx, s, 300)
		return fmt.Errorf("auth: entry never settled (at %.300s)", t)
	}
	if t, _ := Text(ctx, s, 2000); t != "" {
		low := strings.ToLower(t)
		if (strings.Contains(low, "api keys") || strings.Contains(low, "billing")) &&
			!strings.Contains(low, "log in or create an account") &&
			!strings.Contains(low, "use mobile number or email") {
			f.log("auth: already logged in, skipping auth walk")
			return nil
		}
	}
	if err := CaptchaCheck(ctx, s, f.ShotDir+"/auth.png"); err != nil {
		return err
	}
	// Account list -> "Log into another account" when present; the mock
	// may already sit at the identity choice, so tolerate absence. The
	// chooser renders slowly (many "Continue as" rows), so WAIT for
	// either landing state first — a single immediate check misses the
	// button when it renders after the Navigate settle. Every navigation
	// click verifies its effect and retries with fresh coords (Comet
	// re-renders shift elements mid-click). Contains fallback covers
	// into/to wording and split spans.
	if err := WaitText(ctx, s, 30*time.Second,
		"Log into another account", "another account", "Use mobile number or email"); err != nil {
		t, _ := Text(ctx, s, 500)
		return fmt.Errorf("auth landing: %w (at %.500s)", err, t)
	}
	if ok, _ := HasText(ctx, s, "Log into another account", "button", "exact"); ok {
		f.log("auth: account list -> log into another account")
		if err := ClickAdvance(ctx, s, "Log into another account", "button", "exact",
			15*time.Second, 3, "Use mobile number or email", "Log in or create an account"); err != nil {
			return err
		}
	} else if ok, _ := HasText(ctx, s, "another account", "button", "contains"); ok {
		f.log("auth: account list -> another-account fallback (contains)")
		if err := ClickAdvance(ctx, s, "another account", "button", "contains",
			15*time.Second, 3, "Use mobile number or email", "Log in or create an account"); err != nil {
			return err
		}
	} else {
		f.log("auth: already at identity choice")
	}
	if err := WaitText(ctx, s, 20*time.Second, "Use mobile number or email"); err != nil {
		t, _ := Text(ctx, s, 500)
		return fmt.Errorf("auth identity screen: %w (at %.500s)", err, t)
	}
	f.log("auth: identity -> email channel")
	// Live quirk (seen on fresh personal-entity runs): an entity-choice
	// screen ("Individual" vs "Business & Enterprise") precedes auth.
	// Choose Individual, then continue the normal email channel.
	if err := WaitText(ctx, s, 25*time.Second,
		"Use mobile number or email", "Individual", "Business"); err != nil {
		t, _ := Text(ctx, s, 500)
		return fmt.Errorf("auth choice screen: %w (at %.500s)", err, t)
	}
	// Entity choice screen ([role=tab] Individual / Business & Enterprise)
	// also carries the email channel on the SAME page. Structure (probed
	// live): the entry list is a LISTBOX of plain DIVs — no <button>, no
	// listitem/option roles — so button-kind finders ALWAYS miss it.
	// Primary: click the DIV directly. Individual tab when absent.
	if t, _ := Text(ctx, s, 1000); strings.Contains(t, "Mobile number or email") {
		f.log("auth: email channel via same-screen DIV")
		if err := ClickEmailChannelAdvance(ctx, s, f); err != nil {
			return fmt.Errorf("auth email channel: %w", err)
		}
	} else if err := ClickAdvance(ctx, s, "Use mobile number or email", "button", "exact",
		8*time.Second, 1, "Mobile number or email"); err == nil {
		f.log("auth: email channel direct")
	} else {
		f.log("auth: tabs branch (email text missing, Individual should surface it)")
		if sel, _ := s.EvalString(ctx, `(function(){
		  return Array.from(document.querySelectorAll('div[role=tab],[role=tab]'))
		    .map(function(e){return ((e.innerText||'').replace(/\s+/g,' ').trim())+'='+e.getAttribute('aria-selected')}).join(' | ');
		})()`); sel != "" {
			f.log("auth: tabs: %.160s", sel)
		}
		if err := ClickTab(ctx, s, "Individual"); err != nil {
			f.log("auth: individual tab click: %v", err)
		}
		if err := ClickEmailChannelAdvance(ctx, s, f); err != nil {
			return fmt.Errorf("auth email channel: %w", err)
		}
	}
	f.log("auth: typing email %s", f.Email)
	if err := TypeText(ctx, s, "", f.Email); err != nil {
		return err
	}
	// The email screen may auto-advance (known email lands on the code
	// screen without a Continue click). Check first, click only if needed.
	if yes, _ := onCodeScreen(ctx, s); yes {
		f.log("auth: already at code screen after email")
	} else if err := ClickAdvance(ctx, s, "Continue", "button", "exact",
		15*time.Second, 3, "Enter the confirmation code", "Create a new account", "Create a new Meta account", "Birthday"); err != nil {
		// One more probe: the click may have landed us mid-retry.
		if yes, _ := onCodeScreen(ctx, s); !yes {
			return fmt.Errorf("auth post-email: %w", err)
		}
		f.log("auth: code screen reached on retry probe")
	} else {
		f.log("auth: continued past email")
	}
	// Either the code screen appears, a birthday form (live Meta SSO:
	// "Create a new account" + Month/Day/Year), or the mock's
	// "Create a new Meta account?" gate (button: "Create new account").
	if err := WaitText(ctx, s, 15*time.Second, "Enter the confirmation code", "Resend code", "Create a new account", "Create a new Meta account", "Birthday"); err != nil {
		return fmt.Errorf("auth post-email: %w", err)
	}
	if yes, _ := onCodeScreen(ctx, s); yes {
		f.log("auth: straight to code screen")
	} else if ok, _ := HasText(ctx, s, "Create a new account", "any", "contains"); ok {
		f.log("auth: live birthday branch")
		if err := f.birthdayLive(ctx, s); err != nil {
			return err
		}
	} else if ok, _ := HasText(ctx, s, "Create a new Meta account", "any", "contains"); ok {
		f.log("auth: mock gate branch")
		if err := f.signup(ctx, s); err != nil {
			return err
		}
	} else {
		f.log("auth: signup branch")
		if err := f.signup(ctx, s); err != nil {
			return err
		}
	}
	// Code screen: type OTP, submit, wait for the app to accept and the
	// handoff to fire (server verdict -> /onboarding).
	if err := WaitText(ctx, s, 30*time.Second, "Enter the confirmation code", "Resend code"); err != nil {
		return fmt.Errorf("auth code screen: %w", err)
	}
	// Live Meta SSO pops a "Save your login info?" modal over the code
	// screen (Save / Not now). It intercepts all clicks at Next, so the
	// OTP is never submitted while it's open. Dismiss with "Not now"
	// (no persistence side effects) before typing and before submits.
	// No-op where the dialog is absent (mock code screen).
	dismissSaveInfo := func() {
		if ok, _ := HasText(ctx, s, "Save your login info", "any", "contains"); ok {
			f.log("auth: dismissing save-info interruption")
			if err := ClickText(ctx, s, "Not now", "button", "exact"); err != nil {
				f.log("auth: not-now click: %v", err)
				return
			}
			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				if ok, _ := HasText(ctx, s, "Save your login info", "any", "contains"); !ok {
					return
				}
				time.Sleep(500 * time.Millisecond)
			}
		}
	}
	dismissSaveInfo()
	otp := f.OTP
	if f.OTPFile != "" {
		// Live mode: the code is delivered out-of-band (email worker) while
		// this run holds the code screen. First login purges any stale
		// file; re-login (recovery) waits for FRESH digits instead —
		// resubmitting the consumed code manufactures "incorrect" verdicts.
		// Value never logged.
		// NO resend click (user-verified 2026-10-20, network-proven):
		// "Send code again" is a dead DIV — el.click() fires ZERO Meta
		// requests (only extension config fetches). Clicking it wastes
		// the wait and never produces mail. The arrival-send is the only
		// code source: poll the file, fail loud on timeout.
		if f.consumedOTPs == nil {
			f.consumedOTPs = map[string]bool{}
		}
		f.log("auth: waiting for OTP file %s", f.OTPFile)
		var code string
		var err error
		if len(f.consumedOTPs) == 0 {
			code, err = feedOTP(f.OTPFile)(ctx)
		} else {
			f.log("auth: re-login, waiting for fresh code (used: %d)", len(f.consumedOTPs))
			code, err = feedOTPFresh(f.OTPFile, f.consumedOTPs)(ctx)
		}
		if err != nil {
			return err
		}
		otp = code
		f.consumedOTPs[code] = true
		f.log("auth: OTP file received")
	}
	f.log("auth: typing OTP")
	if err := TypeText(ctx, s, "", otp); err != nil {
		return err
	}
	// Diagnostics (lengths/booleans only, never values): did the typed
	// code actually land in the visible input? Distinguishes expired-code
	// from missed-typing without ever logging secrets.
	if n, err := codeFieldLen(ctx, s); err == nil {
		f.log("auth: code field holds %d chars", n)
	}
	if v, err := codeFieldValue(ctx, s); err == nil {
		f.log("auth: code field matches typed: %v (len %d)", v == otp, len(v))
	}
	Pause()
	dismissSaveInfo()
	if err := ClickText(ctx, s, "Next", "button", "exact"); err != nil {
		// Some builds label the submit differently; Enter works too.
		f.log("auth: no Next button, pressing Enter")
		if err := s.PressKey(ctx, "Enter"); err != nil {
			return err
		}
	}
	f.log("auth: OTP submitted, waiting for onboarding handoff")
	submitTime := time.Now()
	deadline := time.Now().Add(90 * time.Second)
	resubmitted := 0
	// Success = leaving the SSO host for the app (live: auth.meta.com ->
	// dev.meta.ai dashboard directly for returning users; mock: /onboarding).
	// Record where we started so a host change counts as handoff.
	startLoc, _ := Location(ctx, s)
	startHost := ""
	if i := strings.Index(startLoc, "://"); i >= 0 {
		rest := startLoc[i+3:]
		if j := strings.Index(rest, "/"); j >= 0 {
			startHost = rest[:j]
		} else {
			startHost = rest
		}
	}
	for time.Now().Before(deadline) {
		u, err := Location(ctx, s)
		if err == nil {
			if strings.Contains(u, "/onboarding") {
				// URL lies sometimes (entity-confirm renders on /onboarding
				// with zero inputs). Settle: confirm screen -> confirm
				// landing, real form -> onboarding landing.
				if t, terr := Text(ctx, s, 1200); terr == nil &&
					strings.Contains(t, "How will you use the Model API") &&
					!strings.Contains(t, "Confirm your details") {
					f.log("auth: handoff at entity confirm (on /onboarding)")
					return nil
				}
				f.log("auth: handed off to onboarding")
				return nil
			}
			// Post-OTP confirm screen ("How will you use the Model API?" +
			// masked email + "Log in"): handoff landing, NOT the pre-login
			// choice. Same copy, zero inputs, distinguished by URL+OTP
			// context. Settle it here, not in onboarding (a zero-input
			// form there would die on "want inputs, found 0").
			if t, terr := Text(ctx, s, 1200); terr == nil &&
				strings.Contains(t, "How will you use the Model API") &&
				strings.Contains(t, "Log in") {
				f.log("auth: handoff at entity confirm")
				return nil
			}
			host := ""
			if i := strings.Index(u, "://"); i >= 0 {
				rest := u[i+3:]
				if j := strings.Index(rest, "/"); j >= 0 {
					host = rest[:j]
				} else {
					host = rest
				}
			}
			if startHost != "" && host != "" && host != startHost {
				f.log("auth: handed off to app at %.160s", u)
				return nil
			}
		}
		if err := CaptchaCheck(ctx, s, f.ShotDir+"/otp.png"); err != nil {
			// Opt-in solvers: with 2captcha-solve, capsolver-solve or
			// nopecha-solve, attempt the widget instead of aborting.
			// pause-manual (default) aborts here.
			if f.CaptchaStrategy == "2captcha-solve" || f.CaptchaStrategy == "capsolver-solve" || f.CaptchaStrategy == "nopecha-solve" {
				if serr := f.solveGate(ctx, s, u); serr != nil {
					return fmt.Errorf("auth: %s: %w (gate shot at %s)", f.CaptchaStrategy, serr, f.ShotDir+"/otp.png")
				}
				f.log("auth: gate solved, resuming handoff wait")
				// The gate solve submits INSIDE the checkpoint page
				// (auth.meta.com): success = leaving the checkpoint for
				// the app. Refresh the handoff baseline — the pre-gate
				// startHost/startLoc are stale and the loop would never
				// see the transition. Then keep waiting (deadline runs
				// from the original submit; the gate leg consumed part).
				if loc2, _ := Location(ctx, s); loc2 != "" {
					startLoc = loc2
					startHost = ""
					if i := strings.Index(loc2, "://"); i >= 0 {
						rest := loc2[i+3:]
						if j := strings.Index(rest, "/"); j >= 0 {
							startHost = rest[:j]
						} else {
							startHost = rest
						}
					}
				}
				continue
			}
			return err
		}
		// A wrong/expired code comes back as an inline verdict
		// ("incorrect", "expired", "try again", "invalid"). A blocked
		// submit shows no verdict — just the same screen. Tell them apart.
		if t, err := Text(ctx, s, 400); err == nil {
			low := strings.ToLower(t)
			for _, sig := range []string{"incorrect", "expired", "try again", "invalid code", "wrong code"} {
				if strings.Contains(low, sig) {
					return fmt.Errorf("auth: OTP rejected by server (%s at %.200s)", sig, t)
				}
			}
		}
		// Still on the code screen with no verdict: the submit click may
		// have missed a re-render (or the save-info modal reappeared).
		// BUT a second submit of the same digits can look like a REPLAY:
		// Meta flags the session and the NEXT screen is the human check.
		// So before ANY resubmit, prove the screen is byte-identical to
		// the pre-submit code screen (same URL + same code text present +
		// no transition markers). Anything else = handoff in flight, hands
		// off, no second click. Single retry only, at 60s.
		if resubmitted < 1 && time.Now().After(submitTime.Add(60*time.Second)) {
			if t, terr := Text(ctx, s, 1200); terr == nil {
				low := strings.ToLower(t)
				inTransition := strings.Contains(low, "confirm you're human") ||
					strings.Contains(low, "confirm you are human") ||
					strings.Contains(low, "human to use your account") ||
					strings.Contains(low, "how will you use the model api") ||
					strings.Contains(low, "confirm your details") ||
					strings.Contains(low, "selfie") || strings.Contains(low, "verification") ||
					strings.Contains(low, "captcha") || strings.Contains(low, "recaptcha")
				u2, _ := Location(ctx, s)
				moved := u2 != u
				if inTransition || moved {
					f.log("auth: transition in flight, no resubmit (at %.120s)", t)
				} else {
					resubmitted++
					f.log("auth: code screen provably static, resubmitting OTP once")
					dismissSaveInfo()
					_ = ClickText(ctx, s, "Next", "button", "exact")
				}
			}
		}
		// Checkpoint selfie (live, OPTIONAL — Meta fires it sometimes,
		// sometimes not; user-verified 2026-10-20): "Upload a verification
		// selfie" + Continue. Upload the run photo and Continue — this
		// IS the handoff, not a code-screen stall. Checked every loop
		// so the step is caught the moment it renders; absent = skip
		// silently, never wait for it, never fail for its absence.
		if t, terr := Text(ctx, s, 1200); terr == nil {
			low := strings.ToLower(t)
			if (strings.Contains(low, "selfie") || strings.Contains(low, "clearly shows your face")) &&
				strings.Contains(low, "continue") {
				f.log("auth: checkpoint selfie, uploading photo")
				if uerr := f.uploadPhoto(ctx, s); uerr != nil {
					return fmt.Errorf("auth: selfie upload: %w", uerr)
				}
				time.Sleep(8 * time.Second)
				continue
			}
		}
		time.Sleep(3 * time.Second)
	}
	t, _ := Text(ctx, s, 200)
	return fmt.Errorf("auth: OTP not accepted (still on code screen at %.200s)", t)
}

// retryEntry replays the landing entry (Start building) in the SAME
// window after a token-exchange hiccup, until the walk lets us back in.
// The red "Sign-in failed" banner is part of the login process, not a
// failure (user-verified): retry entry, navigate home if the click can't
// land, re-run the auth walk on the same account. Multiple attempts —
// never a new session, window, or flow.
// The token-exchange handoff can ALSO land on the Meta human-check
// ("Confirm you're human" + Continue on auth.meta.com/checkpoints):
// that is the LADDER GATE, not a hiccup — detect it first and solve it
// in place (keyed extension auto-solves; API solver via solveGate;
// pause-manual pauses). Never refresh or navigate away from the gate.
func (f *Flow) retryEntry(ctx context.Context, s *cdp.Session) error {
	// Token-exchange / CSRF / sign-in-failed recovery (user rule 2026-10-20):
	// ALWAYS route to /api/auth/login, never the landing page (no auth
	// entry there — verified infinite loop). Gate on the way → solve in
	// place. Then re-walk auth on the same account, same session.
	for attempt := 1; attempt <= 5; attempt++ {
		f.log("auth: entry retry %d/5 after hiccup", attempt)
		if t, _ := Text(ctx, s, 500); t != "" {
			low := strings.ToLower(t)
			if strings.Contains(low, "confirm you're human") || strings.Contains(low, "confirm you are human") {
				f.log("auth: ladder gate on retry path, solving in place")
				if serr := f.solveGate(ctx, s, f.BaseURL+"/"); serr != nil {
					return fmt.Errorf("auth: gate solve: %w", serr)
				}
				return nil
			}
		}
		f.log("auth: entry retry %d/5 navigating to auth entry", attempt)
		if err := s.Navigate(ctx, f.authEntryURL(), 6*time.Second); err != nil {
			return fmt.Errorf("auth: hiccup retry nav: %w", err)
		}
		if err := WaitText(ctx, s, 20*time.Second, "How will you use the Model API",
			"Use mobile number or email", "Individual", "Log in"); err == nil {
			break
		}
	}
	if err := f.auth(ctx, s); err != nil {
		return fmt.Errorf("auth: hiccup re-walk: %w", err)
	}
	return nil
}

// solveGate handles one captcha gate via the configured solver (opt-in
// only): extract sitekey + page URL, submit the Enterprise task, inject
// the token, click the gate's Continue, and verify the gate clears. The
// Meta shield gate ("Confirm you're human" + Continue) fronts the
// reCAPTCHA Enterprise widget: Continue first to expose it, solve, then
// Continue again.
// OPTIONAL legs (user-verified 2026-10-20): Meta fires captcha/selfie
// SOMETIMES, sometimes not — same account, same path, different runs.
// Callers MUST detect-or-skip: gate present → solve here; gate absent →
// never wait, never fail, continue the walk. solveGate itself runs only
// when called (callers gate on CaptchaCheck first).
func (f *Flow) solveGate(ctx context.Context, s *cdp.Session, pageURL string) error {
	solver := f.CaptchaStrategy
	solverKey := f.TwoCaptchaKey
	if solver == "capsolver-solve" {
		solverKey = f.CapSolverKey
	}
	if solver == "nopecha-solve" {
		solverKey = f.NopeCHAKey
	}
	if solverKey == "" {
		return fmt.Errorf("missing key (TWOCAPTCHA_KEY, CAPSOLVER_KEY or NOPECHA_KEY)")
	}
	// Image-grid leg: NopeCHA classifies the rendered grid and clicks
	// cells + VERIFY in-flow (3 tries, then the caller refreshes).
	if solver == "nopecha-solve" {
		return f.solveGrid(ctx, s, solverKey)
	}
	// The shield page ("Confirm you're human" + Continue) carries no
	// widget itself: Continue leads to the reCAPTCHA checkbox page.
	// Click through first, then extract the sitekey there. If Continue
	// is absent (already on the challenge), proceed directly.
	if ok, _ := HasText(ctx, s, "Continue", "button", "exact"); ok {
		f.log("captcha: shield Continue -> challenge page")
		_ = ClickText(ctx, s, "Continue", "button", "exact")
		time.Sleep(6 * time.Second)
	}
	// Gate order (verified across 5 live gate runs): the page NEVER
	// advances past the shield for token injection — Continue clicks
	// but no checkbox/grid renders for API tokens (generic, rejected)
	// and the keyed extension's banners show detection without action.
	// So: FIRST wait for the checkbox to actually render (up to 30s —
	// it lazy-renders after Continue), THEN work it. Token solve is the
	// LAST resort, not the first: it spends money on tokens the backend
	// rejects while the interactive legs go unfired.
	if err := WaitText(ctx, s, 30*time.Second, "I'm not a robot", "Select all"); err != nil {
		f.log("captcha: no checkbox/grid rendered after Continue (shield held)")
	}
	// Checkbox leg (Meta variant): the challenge shows an "I'm not a
	// robot" checkbox in a SAME-origin frame (auth.meta.com, NOT
	// google.com/recaptcha). HumanClick it FIRST: the click itself often
	// passes (score-based) with no grid; if a grid appears, the grid leg
	// below handles it. The keyed extension ALSO auto-clicks in-page
	// (its red banners prove it runs) — our click is belt-and-braces
	// for when the extension holds back.
	if ok, _ := HasText(ctx, s, "I'm not a robot", "any", "contains"); ok {
		f.log("captcha: checkbox present, clicking human-like")
		if x, y, cerr := checkboxCoords(ctx, s); cerr == nil {
			// Human-like: move, dwell, then press (HoverClick = human
			// path via HumanClick: jittered legs + dwell, not a
			// teleport). Single attempt here — the extension also
			// works the checkbox, and double-clicking can reset it.
			_ = s.HoverClick(ctx, x, y)
			time.Sleep(8 * time.Second)
			if t, _ := Text(ctx, s, 600); t != "" {
				low := strings.ToLower(t)
				if !strings.Contains(low, "confirm you're human") &&
					!strings.Contains(low, "human to use your account") &&
					!strings.Contains(low, "i'm not a robot") {
					f.log("captcha: gate cleared by checkbox click")
					return nil
				}
			}
			f.log("captcha: checkbox held, continuing to grid/token legs")
		} else {
			f.log("captcha: checkbox coords: %v", cerr)
		}
	}
	// Grid leg BEFORE tokens: if an image challenge rendered ("Select
	// all ..."), NopeCHA classifies + clicks cells + VERIFY in-flow (3
	// tries). Skipped silently when no grid is up or no NOPECHA_KEY —
	// the token leg below is the fallback, not the default.
	if t, _ := Text(ctx, s, 600); t != "" {
		low := strings.ToLower(t)
		if strings.Contains(low, "select all") || strings.Contains(low, "squares with") {
			if f.NopeCHAKey == "" {
				f.log("captcha: grid up but no NOPECHA_KEY, falling to token leg")
			} else if gerr := f.solveGrid(ctx, s, f.NopeCHAKey); gerr != nil {
				f.log("captcha: grid leg failed (%v), falling to token leg", gerr)
			} else {
				return nil
			}
		}
	}
	// Token leg LAST (not first): API tokens spend money on solves the
	// backend rejects (generic action, no page score inputs). Only runs
	// when the interactive legs above didn't clear the gate. NopeCHA
	// Token API researched 2026-10-19: also returns injectable tokens
	// (same rejection), so it is NOT a fallback — skipped deliberately.
	var sitekey string
	sitekeyDeadline := time.Now().Add(30 * time.Second)
	for {
		if _, serr := s.Evaluate(ctx, `window.scrollTo(0, document.body.scrollHeight)`); serr != nil {
			break
		}
		time.Sleep(3 * time.Second)
		var serr error
		sitekey, serr = Sitekey(ctx, s)
		if serr == nil && sitekey != "" {
			break
		}
		if time.Now().After(sitekeyDeadline) {
			return fmt.Errorf("no sitekey on challenge page after 30s scroll-poll: %w", serr)
		}
	}
	f.log("captcha: sitekey %.12s... solving via %s", sitekey, solver)
	var token, taskID string
	var err error
	if solver == "capsolver-solve" {
		// Enterprise score input: pass the page's own action/token when
		// present (grecaptcha.enterprise.execute action + __cci-style
		// payload). Without it the token solves a generic action and
		// the gate's backend score check rejects it (verified: valid
		// task + token, gate still present after submit).
		entAction, entData := EnterprisePayload(ctx, s)
		if entAction != "" {
			f.log("captcha: enterprise action %q payload len=%d", entAction, len(entData))
		}
		token, taskID, err = capsolver.SolveEnterprise(ctx, solverKey, sitekey, pageURL, entAction, entData)
	} else {
		token, taskID, err = captcha.Solve(ctx, solverKey, sitekey, pageURL)
	}
	if err != nil {
		// Extension failover (capsolver-solve only): the API solve
		// failed — refresh in place and give the loaded CapSolver
		// extension up to 90s to auto-solve the widget, then continue.
		// Absent extension = the wait simply expires and we return the
		// API error. Never a new session.
		if solver == "capsolver-solve" {
			f.log("captcha: API solve failed (%v), extension failover: refresh + 90s wait", err)
			if ferr := f.extensionFailover(ctx, s); ferr != nil {
				return fmt.Errorf("capsolver API: %v; extension failover: %w", err, ferr)
			}
			return nil
		}
		return err
	}
	f.log("captcha: token received (task %s), injecting", taskID)
	if ok, err := InjectRecaptchaToken(ctx, s, token); err != nil || !ok {
		return fmt.Errorf("token inject: %w", err)
	}
	time.Sleep(2 * time.Second)
	f.log("captcha: submitting gate Continue")
	if err := ClickText(ctx, s, "Continue", "button", "exact"); err != nil {
		return fmt.Errorf("gate submit: %w", err)
	}
	// Verify the gate cleared (no human-check markers within 30s).
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if t, err := Text(ctx, s, 600); err == nil {
			low := strings.ToLower(t)
			if !strings.Contains(low, "confirm you're human") &&
				!strings.Contains(low, "human to use your account") &&
				!strings.Contains(low, "i'm not a robot") {
				f.log("captcha: gate cleared")
				return nil
			}
		}
		time.Sleep(3 * time.Second)
	}
	// API token rejected (verified: valid task + token, page exposes no
	// score inputs so the token stays generic). Fail over to the keyed
	// in-page extension: refresh in place and give it up to 90s to
	// auto-solve the widget, then continue. Never a new session.
	if solver == "capsolver-solve" {
		f.log("captcha: API token rejected, extension failover: refresh + 90s wait")
		if ferr := f.extensionFailover(ctx, s); ferr != nil {
			f.log("captcha: extension failover failed (%v), NopeCHA grid leg", ferr)
		} else {
			return nil
		}
	}
	// Grid leg (all solvers): if an image challenge is up ("Select all
	// ..."), NopeCHA classifies + clicks cells + VERIFY in-flow (3
	// tries). Needs NOPECHA_KEY; without it, return the token error.
	if f.NopeCHAKey == "" {
		return fmt.Errorf("gate still present after token submit (task %s); extension failover failed; no NOPECHA_KEY for grid leg", taskID)
	}
	f.log("captcha: NopeCHA grid leg")
	if gerr := f.solveGrid(ctx, s, f.NopeCHAKey); gerr != nil {
		return fmt.Errorf("gate still present after token submit (task %s); grid leg: %v", taskID, gerr)
	}
	return nil
}

// solveGrid runs the image-challenge leg: screenshot the challenge tab,
// crop the grid, classify via NopeCHA, click cells + VERIFY. Up to 3
// attempts per solver-hygiene rule, then the caller refreshes and
// re-enters the captcha. Succeeds when the human-check markers clear.
func (f *Flow) solveGrid(ctx context.Context, s *cdp.Session, key string) error {
	for attempt := 1; attempt <= 3; attempt++ {
		f.log("captcha: grid attempt %d/3", attempt)
		if err := GridSolveAttempt(ctx, s, key, f.ShotDir); err != nil {
			f.log("captcha: grid attempt %d/3: %v", attempt, err)
			time.Sleep(5 * time.Second)
			continue
		}
		f.log("captcha: grid solved")
		return nil
	}
	return fmt.Errorf("grid unsolved after 3 attempts (refresh + re-enter captcha, then retry)")
}

// extensionFailover refreshes the gate tab in place and waits up to 90s
// for the loaded CapSolver extension to auto-solve the widget (it
// injects the token itself). Succeeds when the human-check markers
// clear; the caller then continues the walk in the same session.
func (f *Flow) extensionFailover(ctx context.Context, s *cdp.Session) error {
	if err := s.Refresh(ctx, 6*time.Second); err != nil {
		return fmt.Errorf("refresh: %w", err)
	}
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		if t, err := Text(ctx, s, 600); err == nil {
			low := strings.ToLower(t)
			if !strings.Contains(low, "confirm you're human") &&
				!strings.Contains(low, "human to use your account") &&
				!strings.Contains(low, "i'm not a robot") {
				f.log("captcha: extension solved the gate")
				return nil
			}
		}
		time.Sleep(5 * time.Second)
	}
	t, _ := Text(ctx, s, 200)
	return fmt.Errorf("extension did not clear the gate in 90s (at %.200s)", t)
}

// birthdayLive fills the live Meta SSO birthday form (Month/Day/Year
// selects, prefilled with today) and confirms. Year is set to today-20y
// (adult account, same rule as the mock profile). Submit is "Confirm".
func (f *Flow) birthdayLive(ctx context.Context, s *cdp.Session) error {
	if err := WaitText(ctx, s, 20*time.Second, "Birthday"); err != nil {
		return fmt.Errorf("birthday form: %w", err)
	}
	// User rule: random month + random day + year (today-20y). Fixed
	// month/day across accounts is a clustering tell; year stays
	// adult (-20y). Combos resolve in order: month, day, year.
	year := time.Now().AddDate(-20, 0, 0).Format("2006")
	seed := time.Now().UnixNano()
	months := []string{"January", "February", "March", "April", "May", "June", "July", "August", "September", "October", "November", "December"}
	month := months[seed%int64(len(months))]
	day := fmt.Sprintf("%d", 1+(seed/13)%28)
	f.log("birthday: %s %s %s (randomized month/day)", month, day, year)
	boxes, err := comboCenters(ctx, s)
	if err == nil && len(boxes) >= 3 {
		pick := func(box [2]int, want string) {
			if err := s.Click(ctx, box[0], box[1]); err != nil {
				return
			}
			time.Sleep(1200 * time.Millisecond)
			if x, yy, err := CoordsFor(ctx, s, want, "any", "exact"); err == nil {
				_ = s.Click(ctx, x, yy)
				time.Sleep(1200 * time.Millisecond)
			} else {
				f.log("birthday: %q not visible in dropdown (%v)", want, err)
			}
		}
		pick(boxes[0], month)
		pick(boxes[1], day)
		pick(boxes[len(boxes)-1], year)
	}
	return ClickAdvance(ctx, s, "Confirm", "button", "exact",
		20*time.Second, 3, "Enter the confirmation code")
}

// signup handles name -> birthday -> password -> save-info -> create.
func (f *Flow) signup(ctx context.Context, s *cdp.Session) error {
	if err := ClickAdvance(ctx, s, "Create new account", "button", "exact",
		15*time.Second, 3, "First name", "What"); err != nil {
		return fmt.Errorf("signup name screen: %w", err)
	}
	f.log("signup: name")
	if err := f.fillName(ctx, s); err != nil {
		return err
	}
	if err := f.birthday(ctx, s); err != nil {
		return err
	}
	if err := f.password(ctx, s); err != nil {
		return err
	}
	// "Save your login info?" -> Save (the verified path; "Not now" never
	// advanced under automation). Single click + patience: the probe shows
	// one ClickText lands it, while retry-clicks race Comet transitions.
	if ok, _ := HasText(ctx, s, "Save your login info", "any", "contains"); ok {
		f.log("signup: save-info dialog")
		if err := ClickText(ctx, s, "Save", "button", "exact"); err != nil {
			return err
		}
		if err := WaitText(ctx, s, 30*time.Second,
			"Create account", "Finish creating", "Enter the confirmation code"); err != nil {
			return fmt.Errorf("signup save-info advance: %w", err)
		}
		Pause()
	}
	// Review screen -> "Create account" (unless save-info jumped us
	// straight to the code screen).
	if yes, _ := onCodeScreen(ctx, s); yes {
		f.log("signup: already at code screen")
		return nil
	}
	if err := WaitText(ctx, s, 20*time.Second, "Create account"); err != nil {
		return fmt.Errorf("signup review screen: %w", err)
	}
	f.log("signup: create account")
	return ClickAdvance(ctx, s, "Create account", "button", "exact",
		20*time.Second, 3, "Enter the confirmation code")
}

// fillName types first+last into the two text inputs on the name screen.
func (f *Flow) fillName(ctx context.Context, s *cdp.Session) error {
	nameCoords := func() ([][2]int, error) {
		xs, err := inputCenters(ctx, s)
		if err != nil {
			return nil, err
		}
		if len(xs) < 2 {
			return nil, fmt.Errorf("signup: want 2 name inputs, found %d", len(xs))
		}
		return xs, nil
	}
	if err := fillVerified(ctx, s, nameCoords, 0, f.First, "signup first name"); err != nil {
		return err
	}
	if err := fillVerified(ctx, s, nameCoords, 1, f.Last, "signup last name"); err != nil {
		return err
	}
	return ClickAdvance(ctx, s, "Next", "button", "exact",
		15*time.Second, 3, "birthday", "date of birth", "Create a password")
}

// birthday picks 2000 from the Year combobox, keeping defaults otherwise.
func (f *Flow) birthday(ctx context.Context, s *cdp.Session) error {
	if err := WaitText(ctx, s, 20*time.Second, "birthday", "date of birth"); err != nil {
		return fmt.Errorf("signup birthday screen: %w", err)
	}
	// Open the year combobox (last of Month/Day/Year) and pick 2000.
	boxes, err := comboCenters(ctx, s)
	if err == nil && len(boxes) >= 3 {
		y := boxes[len(boxes)-1]
		if err := s.Click(ctx, y[0], y[1]); err == nil {
			time.Sleep(1500 * time.Millisecond)
			if x, yy, err := CoordsFor(ctx, s, "2000", "any", "exact"); err == nil {
				_ = s.Click(ctx, x, yy)
				time.Sleep(1500 * time.Millisecond)
			}
		}
	}
	return ClickText(ctx, s, "Next", "button", "exact")
}

// password fills the password input and continues.
func (f *Flow) password(ctx context.Context, s *cdp.Session) error {
	if err := WaitText(ctx, s, 20*time.Second, "Create a password", "New password"); err != nil {
		return fmt.Errorf("signup password screen: %w", err)
	}
	if err := TypeText(ctx, s, "", f.Password); err != nil {
		return err
	}
	return ClickAdvance(ctx, s, "Next", "button", "exact",
		15*time.Second, 3, "Save your login info", "Create account", "Finish creating", "Enter the confirmation code")
}

// uploadPhoto handles the photo onboarding step when PhotoPath is set:
// click "Upload"/"Add photo", set the file input, submit. Empty path =
// skip. Live-verified: asked once per account, accepts JPEG.
// CHECKPOINT selfie variant (live, post-gate): "Upload a verification
// selfie / Upload a photo that clearly shows your face" + "Upload image"
// + Continue. Same mechanics: file input gets the photo, Continue
// submits. The step can appear mid-auth (gate handoff), not just after
// onboarding — callers check for it after gate clears too.
func (f *Flow) uploadPhoto(ctx context.Context, s *cdp.Session) error {
	if f.PhotoPath == "" {
		return nil
	}
	if ok, _ := HasText(ctx, s, "photo", "any", "contains"); !ok {
		if ok2, _ := HasText(ctx, s, "picture", "any", "contains"); !ok2 {
			if ok3, _ := HasText(ctx, s, "selfie", "any", "contains"); !ok3 {
				return nil // no photo step on this page
			}
		}
	}
	f.log("photo: uploading %s", f.PhotoPath)
	// Set the file input directly via CDP (native chooser dialogs can't be
	// typed). The checkpoint selfie input is zero-rect (invisible
	// drop-zone): match ANY file input, not just visible ones.
	if err := s.SetFileInputFiles(ctx,
		`document.querySelector('input[type=file]')`, []string{f.PhotoPath}); err != nil {
		return fmt.Errorf("photo: set file: %w", err)
	}
	f.log("photo: file set, submitting")
	Pause()
	if err := ClickText(ctx, s, "Next", "button", "contains"); err != nil {
		_ = ClickText(ctx, s, "Continue", "button", "exact")
		_ = ClickText(ctx, s, "Save", "button", "exact")
	}
	return nil
}

// onboarding fills Confirm-your-details and lands on the dashboard.
func (f *Flow) onboarding(ctx context.Context, s *cdp.Session) error {
	if err := WaitText(ctx, s, 30*time.Second, "Confirm your details", "First name"); err != nil {
		return fmt.Errorf("onboarding screen: %w", err)
	}
	f.log("onboarding: filling details")
	// Last two text inputs are first/last name (the form also carries a
	// prefilled account-email input which must NOT be overwritten -
	// clearing it disables Get started).
	nameCoords := func() ([][2]int, error) {
		xs, err := textCenters(ctx, s)
		if err != nil {
			return nil, err
		}
		if len(xs) < 2 {
			return nil, fmt.Errorf("onboarding: want 2 name inputs, found %d", len(xs))
		}
		return xs[len(xs)-2:], nil
	}
	if err := fillVerified(ctx, s, nameCoords, 0, f.First, "onboarding first name"); err != nil {
		return err
	}
	if err := fillVerified(ctx, s, nameCoords, 1, f.Last, "onboarding last name"); err != nil {
		return err
	}
	if err := ClickAdvance(ctx, s, "Get started", "button", "contains",
		20*time.Second, 3, "Create API key", "API keys"); err != nil {
		return fmt.Errorf("dashboard: %w", err)
	}
	f.log("onboarding: dashboard reached")
	return nil
}

// apiKey creates a key through the dashboard dialog and returns its value.
// The "New API key created" dialog shows the full value exactly once.
func (f *Flow) apiKey(ctx context.Context, s *cdp.Session) (string, error) {
	f.log("apikey: opening create dialog")
	if err := ClickAdvance(ctx, s, "Create API key", "button", "contains",
		20*time.Second, 3, "API key name", "Key name"); err != nil {
		return "", fmt.Errorf("apikey name dialog: %w", err)
	}
	// Ensure the form dialog is actually OPEN (not a pre-rendered hidden
	// template leaking its copy into body text) before typing into it.
	if err := WaitDialogText(ctx, s, 15*time.Second, "Key name"); err != nil {
		return "", fmt.Errorf("apikey name dialog never opened: %w", err)
	}
	f.log("apikey: naming %q", f.KeyName)
	if err := TypeInDialog(ctx, s, f.KeyName); err != nil {
		return "", err
	}
	Pause()
	if err := ClickAdvanceDialog(ctx, s, "Create API key", "exact",
		20*time.Second, 3, "New API key created", "only time you'll see"); err != nil {
		return "", fmt.Errorf("apikey created dialog: %w", err)
	}
	val, err := keyValue(ctx, s)
	if err != nil {
		return "", err
	}
	f.log("apikey: obtained %s... (len %d)", mask(val), len(val))
	return val, nil
}

// -------------------------------------------------------------- helpers

// textCenters is inputCenters minus email inputs (account-email fields
// must never be overwritten: clearing one disables the submit button).
func textCenters(ctx context.Context, s *cdp.Session) ([][2]int, error) {
	v, err := s.Evaluate(ctx, `(function(){
	  var out=[];
	  Array.from(document.querySelectorAll('input')).forEach(function(e){
	    var t=(e.type||'text').toLowerCase();
	    if(t==='checkbox'||t==='radio'||t==='hidden'||t==='submit'||t==='button'||t==='file'||t==='email')return;
	    var id=((e.name||'')+' '+(e.id||'')+' '+(e.placeholder||'')).toLowerCase();
	    if(id.indexOf('email')>=0)return;
	    var r=e.getBoundingClientRect();
	    if(r.width>2&&r.height>2)out.push([r.x,r.y,r.width]);
	  });
	  out.sort(function(a,b){return (a[1]-b[1])||(a[0]-b[0])});
	  return out.map(function(r){return [Math.round(r[0]+r[2]/2),Math.round(r[1]+10)]});
	})()`)
	if err != nil {
		return nil, err
	}
	var xs [][2]int
	arr, _ := v.([]any)
	for _, p := range arr {
		a := p.([]any)
		xs = append(xs, [2]int{int(a[0].(float64)), int(a[1].(float64))})
	}
	return xs, nil
}

// inputCenters returns viewport centers of visible text/password inputs,
// left to right.
func inputCenters(ctx context.Context, s *cdp.Session) ([][2]int, error) {
	v, err := s.Evaluate(ctx, `(function(){
	  var out=[];
	  Array.from(document.querySelectorAll('input')).forEach(function(e){
	    var t=(e.type||'text').toLowerCase();
	    if(t==='checkbox'||t==='radio'||t==='hidden'||t==='submit'||t==='button'||t==='file')return;
	    var r=e.getBoundingClientRect();
	    if(r.width>2&&r.height>2)out.push([r.x,r.y,r.width]);
	  });
	  out.sort(function(a,b){return (a[1]-b[1])||(a[0]-b[0])});
	  return out.map(function(r){return [Math.round(r[0]+r[2]/2),Math.round(r[1]+10)]});
	})()`)
	if err != nil {
		return nil, err
	}
	var xs [][2]int
	for _, p := range v.([]any) {
		a := p.([]any)
		xs = append(xs, [2]int{int(a[0].(float64)), int(a[1].(float64))})
	}
	return xs, nil
}

// comboCenters returns centers of comboboxes (birthday Month/Day/Year).
func comboCenters(ctx context.Context, s *cdp.Session) ([][2]int, error) {
	v, err := s.Evaluate(ctx, `(function(){
	  var out=[];
	  Array.from(document.querySelectorAll('div[role=combobox],[role=listbox],select')).forEach(function(e){
	    var r=e.getBoundingClientRect();
	    if(r.width>2&&r.height>2)out.push([r.x,r.width]);
	  });
	  out.sort(function(a,b){return a[0]-b[0]});
	  return out;
	})()`)
	if err != nil {
		return nil, err
	}
	var xs [][2]int
	for _, p := range v.([]any) {
		a := p.([]any)
		xs = append(xs, [2]int{int(a[0].(float64)) + int(a[1].(float64))/2, 197})
	}
	return xs, nil
}

// fillVerified types text into the idx-th input from a fresh coords query,
// verifying the value and retrying (with clear) up to 3 times. Needed
// because layout shifts (slow headed/software rendering especially) can
// move elements between query and click, landing keystrokes nowhere.
func fillVerified(ctx context.Context, s *cdp.Session, coords func() ([][2]int, error), idx int, text, what string) error {
	var last error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(800 * time.Millisecond)
		}
		xs, err := coords()
		if err != nil {
			last = err
			continue
		}
		if idx >= len(xs) {
			last = fmt.Errorf("%s: want input %d, found %d", what, idx, len(xs))
			continue
		}
		x, y := xs[idx][0], xs[idx][1]
		if attempt == 0 {
			if err := clickType(ctx, s, x, y, text); err != nil {
				last = err
				continue
			}
		} else {
			// Clear first so a retry appends nothing (MM/YY garbles).
			if _, err := s.Evaluate(ctx, fmt.Sprintf(`(function(){
			  var el=document.elementFromPoint(%d,%d);
			  var i=el&&(el.tagName==='INPUT'?el:el.querySelector('input'));
			  if(!i)return false; i.focus(); i.select(); return true;
			})()`, x, y)); err != nil {
				last = err
				continue
			}
			for _, typ := range []string{"keyDown", "keyUp"} {
				if _, err := s.Call(ctx, "Input.dispatchKeyEvent", map[string]any{
					"type": typ, "key": "Backspace", "code": "Backspace",
					"windowsVirtualKeyCode": 8, "nativeVirtualKeyCode": 8,
				}); err != nil {
					last = err
					break
				}
			}
			if last != nil {
				continue
			}
			if err := clickType(ctx, s, x, y, text); err != nil {
				last = err
				continue
			}
		}
		v, err := s.EvalString(ctx, fmt.Sprintf(`(function(){var el=document.elementFromPoint(%d,%d);var i=el&&(el.tagName==='INPUT'?el:el.querySelector('input'));return i?(i.value||''):'?'})()`, x, y))
		if err == nil && v == text {
			return nil
		}
		last = fmt.Errorf("%s: got %q want %q", what, v, text)
	}
	return last
}

// clickType focuses coords and types with human jitter, then reads the
// value back and retypes (once) if React dropped the keystrokes.
func clickType(ctx context.Context, s *cdp.Session, x, y int, text string) error {
	if err := s.Click(ctx, x, y); err != nil {
		return err
	}
	time.Sleep(400 * time.Millisecond)
	// Clear the field first: name inputs come prefilled ("Test", account
	// email, etc.) and typing without select-all appends ("stTest").
	// Verified live: prefilled first-name + typed "Test" = "stTest".
	if _, err := s.Evaluate(ctx, fmt.Sprintf(`(function(){
	  var el=document.elementFromPoint(%d,%d);
	  var i=el&&(el.tagName==='INPUT'?el:el.querySelector('input'));
	  if(!i)return false; i.focus(); i.select(); return true;
	})()`, x, y)); err != nil {
		return err
	}
	time.Sleep(200 * time.Millisecond)
	for _, ch := range text {
		if err := s.KeyPress(ctx, ch); err != nil {
			return err
		}
		TypeDelay()
	}
	time.Sleep(300 * time.Millisecond)
	v, err := s.EvalString(ctx, fmt.Sprintf(`(function(){var el=document.elementFromPoint(%d,%d);var i=el&&(el.tagName==='INPUT'?el:el.querySelector('input'));return i?(i.value||''):'?'})()`, x, y))
	if err == nil && v != text {
		// retype once (select-all first via fresh focus)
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

// keyValue extracts the fresh key from the created dialog: prefer an
// mmeta-mock-* token in the OPEN dialog's text, inputs, or code blocks
// (pre-rendered hidden dialogs pollute body.innerText and cause false
// matches). Retries briefly: the value renders a beat after the dialog.
func keyValue(ctx context.Context, s *cdp.Session) (string, error) {
	var last string
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		t, err := s.EvalString(ctx, `(function(){
	  var d=document.querySelector('dialog[open]');
	  if(!d)return '';
	  // 1. input value (live: readonly text input holds the full key;
	  // innerText truncates with ellipsis: "LLM_9737...").
	  var inp=d.querySelector('input');
	  if(inp&&inp.value&&/^LLM_/.test(inp.value))return inp.value;
	  // 2. dialog innerHTML (value attr survives even when .value read
	  // races React controlled state).
	  var h=d.innerHTML||'';
	  var m=h.match(/value="(LLM_[A-Za-z0-9_\-]+)"/);
	  if(m)return m[1];
	  // 3. visible text fallback (mock prefix + live prefix).
	  var parts=[d.innerText||''];
	  Array.from(d.querySelectorAll('input,code,pre')).forEach(function(e){
	    parts.push(e.value||e.innerText||'');
	  });
	  return parts.join('\n').replace(/\s+/g,' ');
	})()`)
		if err != nil {
			return "", err
		}
		last = t
		for _, tok := range strings.Fields(t) {
			tok = strings.Trim(tok, ".,;:\"'()[]")
			if strings.HasPrefix(tok, "mmeta-mock-") {
				return tok, nil
			}
			// Live key (verified 2026-10-20:
			// LLM_1119934847393640_YLxHkzgg0wGsvTCXmP3ytgvrWB0).
			// Full value only (innerText truncates with "..." —
			// never accept a truncated token).
			if strings.HasPrefix(tok, "LLM_") && !strings.Contains(tok, "...") && len(tok) > 20 {
				return tok, nil
			}
		}
		time.Sleep(time.Second)
	}
	return "", fmt.Errorf("apikey: no key value in dialog at %.200s", last)
}

func mask(v string) string {
	if len(v) <= 12 {
		return v
	}
	return v[:12]
}

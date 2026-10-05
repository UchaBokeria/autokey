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
	"strings"
	"time"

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
	ShotDir    string // screenshots land here (captcha evidence etc.)
	Log        func(format string, args ...any)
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
	if err := f.onboarding(ctx, s); err != nil {
		_ = s.Screenshot(ctx, f.ShotDir+"/fail-onboarding.png")
		return "", err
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

// onCodeScreen reports whether the OTP screen is showing.
func onCodeScreen(ctx context.Context, s *cdp.Session) (bool, error) {
	t, err := Text(ctx, s, 2000)
	if err != nil {
		return false, err
	}
	return strings.Contains(t, "Enter the confirmation code"), nil
}

// auth walks the Comet mirror to the code screen, submits the OTP, and
// waits for the handoff to /onboarding.
func (f *Flow) auth(ctx context.Context, s *cdp.Session) error {
	f.log("auth: opening %s", f.BaseURL)
	if err := s.Navigate(ctx, f.BaseURL+"/", 6*time.Second); err != nil {
		return err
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
	if err := ClickAdvance(ctx, s, "Use mobile number or email", "button", "exact",
		15*time.Second, 3, "Mobile number or email"); err != nil {
		return err
	}
	f.log("auth: typing email %s", f.Email)
	if err := TypeText(ctx, s, "", f.Email); err != nil {
		return err
	}
	// Either the code screen appears, or the "Create new account" gate.
	if err := ClickAdvance(ctx, s, "Continue", "button", "exact",
		15*time.Second, 3, "Enter the confirmation code", "Create new account"); err != nil {
		return fmt.Errorf("auth post-email: %w", err)
	}
	if yes, _ := onCodeScreen(ctx, s); yes {
		f.log("auth: straight to code screen")
	} else {
		f.log("auth: signup branch")
		if err := f.signup(ctx, s); err != nil {
			return err
		}
	}
	// Code screen: type OTP, submit, wait for the app to accept and the
	// handoff to fire (server verdict -> /onboarding).
	if err := WaitText(ctx, s, 30*time.Second, "Enter the confirmation code"); err != nil {
		return fmt.Errorf("auth code screen: %w", err)
	}
	f.log("auth: typing OTP")
	if err := TypeText(ctx, s, "", f.OTP); err != nil {
		return err
	}
	Pause()
	if err := ClickText(ctx, s, "Next", "button", "exact"); err != nil {
		// Some builds label the submit differently; Enter works too.
		f.log("auth: no Next button, pressing Enter")
		if err := s.PressKey(ctx, "Enter"); err != nil {
			return err
		}
	}
	f.log("auth: OTP submitted, waiting for onboarding handoff")
	deadline := time.Now().Add(90 * time.Second)
	resubmitted := 0
	for time.Now().Before(deadline) {
		u, err := Location(ctx, s)
		if err == nil && strings.Contains(u, "/onboarding") {
			f.log("auth: handed off to onboarding")
			return nil
		}
		if err := CaptchaCheck(ctx, s, f.ShotDir+"/otp.png"); err != nil {
			return err
		}
		// Still on the code screen after a while: the submit click may
		// have missed a re-render, so re-query and click Next again.
		if resubmitted < 2 && time.Now().After(deadline.Add(-60*time.Second)) {
			resubmitted++
			f.log("auth: still on code screen, resubmitting OTP (%d/2)", resubmitted)
			_ = ClickText(ctx, s, "Next", "button", "exact")
		}
		time.Sleep(3 * time.Second)
	}
	t, _ := Text(ctx, s, 200)
	return fmt.Errorf("auth: OTP not accepted (still on code screen at %.200s)", t)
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
	xs, err := inputCenters(ctx, s)
	if err != nil {
		return err
	}
	if len(xs) < 2 {
		return fmt.Errorf("signup: want 2 name inputs, found %d", len(xs))
	}
	if err := clickType(ctx, s, xs[0][0], xs[0][1], f.First); err != nil {
		return err
	}
	if err := clickType(ctx, s, xs[1][0], xs[1][1], f.Last); err != nil {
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

// onboarding fills Confirm-your-details and lands on the dashboard.
func (f *Flow) onboarding(ctx context.Context, s *cdp.Session) error {
	if err := WaitText(ctx, s, 30*time.Second, "Confirm your details", "First name"); err != nil {
		return fmt.Errorf("onboarding screen: %w", err)
	}
	f.log("onboarding: filling details")
	xs, err := textCenters(ctx, s)
	if err != nil {
		return err
	}
	if len(xs) < 2 {
		return fmt.Errorf("onboarding: want 2 name inputs, found %d", len(xs))
	}
	// Last two text inputs are first/last name (the form also carries a
	// prefilled account-email input which must NOT be overwritten -
	// clearing it disables Get started).
	name := xs[len(xs)-2:]
	if err := clickType(ctx, s, name[0][0], name[0][1], f.First); err != nil {
		return err
	}
	if err := clickType(ctx, s, name[1][0], name[1][1], f.Last); err != nil {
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

// clickType focuses coords and types with human jitter, then reads the
// value back and retypes (once) if React dropped the keystrokes.
func clickType(ctx context.Context, s *cdp.Session, x, y int, text string) error {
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

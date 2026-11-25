// Package modal walks modal.com signup → Google auth → Stripe payment →
// CLI token flow → proxy token → shared endpoint, reusing the Meta
// driver's proven techniques (see ../ui, ../billing): CDP-direct, headed
// on Xvfb, per-run master profile copies, real key events everywhere,
// surface-first waits, no reload loops.
package modal

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/uchabokeria/autokey/automation/internal/cdp"
	"github.com/uchabokeria/autokey/automation/internal/nopecha"
	"github.com/uchabokeria/autokey/automation/internal/ui"
)

// Run walks every stage in order, honoring Until for dev iteration.
func (f *Flow) Run(ctx context.Context, s *cdp.Session) (*Result, error) {
	stop := func(stage string) bool { return f.Until == stage }

	if err := f.stageSignup(ctx, s); err != nil {
		return nil, err
	}
	if stop("signup") {
		return &Result{Email: f.GoogleEmail, Workspace: f.workspace, Model: f.Model}, nil
	}
	if err := f.stageWelcome(ctx, s); err != nil {
		return nil, err
	}
	if stop("welcome") {
		return &Result{Email: f.GoogleEmail, Workspace: f.workspace, Model: f.Model}, nil
	}
	if err := f.stageStripe(ctx, s); err != nil {
		return nil, err
	}
	if stop("stripe") {
		return &Result{Email: f.GoogleEmail, Workspace: f.workspace, Model: f.Model}, nil
	}
	res := &Result{Email: f.GoogleEmail, Workspace: f.workspace, Model: f.Model}
	if err := f.stageCLI(ctx, s, res); err != nil {
		return nil, err
	}
	if stop("cli") {
		return res, nil
	}
	if err := f.stageTokensAndEndpoint(ctx, s, res); err != nil {
		return nil, err
	}
	return res, nil
}

// ---------- stage 1: signup + Google OAuth ----------

func (f *Flow) stageSignup(ctx context.Context, s *cdp.Session) error {
	f.step("signup: open %s", signupURL)
	if err := s.Navigate(ctx, signupURL, 6e9); err != nil {
		return err
	}
	if err := ui.WaitText(ctx, s, 20e9, "Continue with Google", "Sign up"); err != nil {
		return fmt.Errorf("signup page: %w", err)
	}
	f.snap(ctx, s, "01-signup")
	if err := ui.ClickAdvance(ctx, s, "Continue with Google", "button", "contains", 15e9, 5,
		"accounts.google.com", "Sign in", "Email"); err != nil {
		return fmt.Errorf("continue-with-google: %w", err)
	}
	f.step("google oauth begin")
	return f.googleLogin(ctx, s)
}

func (f *Flow) googleLogin(ctx context.Context, s *cdp.Session) error {
	// 5h: the phone-verification rate-lock wait happens inside this loop.
	deadline := time.Now().Add(5 * time.Hour)
	for time.Now().Before(deadline) {
		loc, err := ui.Location(ctx, s)
		if err != nil {
			// Page navigating (SPA transition) — settle and re-read.
			f.log("oauth: location read failed (%v), retrying", err)
			time.Sleep(3 * time.Second)
			continue
		}
		switch {
		case strings.Contains(loc, "accounts.google.com"):
			// Guard every step: navigation races throw "js exception"
			// mid-transition — treat as retryable, never fatal (verified:
			// run13 died on one EXACTLY as the captcha passed).
			err := f.stepGuarded(ctx, s)
			if err != nil {
				if strings.Contains(err.Error(), "js exception") ||
					strings.Contains(err.Error(), "navigated") ||
					strings.Contains(err.Error(), "Detached") {
					f.log("oauth: transient eval error (%v), retrying", err)
					time.Sleep(3 * time.Second)
					continue
				}
				return err
			}
		case strings.Contains(loc, "modal.com"):
			f.step("oauth: back on modal (%s)", loc)
			f.snap(ctx, s, "04-oauth-back")
			return nil
		default:
			f.log("oauth: waiting on %.80s", loc)
			time.Sleep(2 * time.Second)
		}
	}
	return errors.New("google oauth: timed out")
}

// stepGuarded runs one oauth loop step (phone leg or googleStep).
func (f *Flow) stepGuarded(ctx context.Context, s *cdp.Session) error {
	if ensurePhoneLeg(ctx, s) {
		return f.phoneLeg(ctx, s)
	}
	return f.googleStep(ctx, s)
}

func (f *Flow) googleStep(ctx context.Context, s *cdp.Session) error {
	f.snap(ctx, s, "09-google-step")
	// Sign-in attempt lock: "/signin/rejected" with "You've tried to
	// sign in too many times" (seen live on both dev01 and dev02 after
	// rapid sign-in cycles). The banner is a page-load snapshot that
	// NEVER updates in place, and every credential submit EXTENDS the
	// lock — so enter the same passive reload-poll wait as the phone
	// leg instead of hammering the account-row chooser.
	if txt, _ := docText(s); strings.Contains(txt, "tried to sign in too many times") {
		f.step("google: sign-in attempt lock — reload-poll every 10 min (no submits)")
		deadline := time.Now().Add(8 * time.Hour)
		for time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return errStatic("run deadline reached during sign-in lock wait")
			case <-time.After(10 * time.Minute):
			}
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
			if !strings.Contains(t2, "tried to sign in too many times") {
				f.step("google: sign-in lock cleared — re-dispatching on the new page state")
				return nil
			}
			loc, _ := ui.Location(ctx, s)
			if strings.Contains(loc, "sessionexpired") || strings.Contains(t2, "You're not signed in") {
				return errStatic("session expired during sign-in lock wait")
			}
		}
		return errWaitDevice
	}
	// Skippable interstitials first (recovery email, consent, promo).
	for _, skip := range []string{"Not now", "Skip", "I agree", "Yes, I'm in", "Confirm"} {
		if ok, _ := ui.HasText(ctx, s, skip, "button", "contains"); ok {
			x, y, err := ui.CoordsFor(ctx, s, skip, "button", "contains")
			if err == nil {
				f.log("google: clicking %q", skip)
				ui.Pause()
				if err := s.HumanClick(ctx, x, y); err != nil {
					return err
				}
				time.Sleep(2 * time.Second)
				return nil
			}
		}
	}
	// Email step. NOTE: Google's identifier field is type=text
	// (id=identifierId) — input[type=email] never matches (verified).
	if selVisible(ctx, s, `input#identifierId`) || selVisible(ctx, s, `input[name=identifier]`) {
		f.step("google: email")
		if err := typeInto(ctx, s, `#identifierId`, f.GoogleEmail); err != nil {
			return err
		}
		return clickGoogleNext(ctx, s)
	}
	// Password step. The visible field is name=Passwd — the first
	// type=password in the DOM is the HIDDEN hiddenPassword helper
	// (typing into it goes nowhere; verified in live runs).
	// CAPTCHA leg: Google shows "Type the text you hear or see" with a
	// distorted-word image on fresh-device logins (verified live). The
	// captcha shares the page with the password field — BOTH must be
	// filled before a single Next (verified: Next with empty password
	// bounces "Enter a password" forever).
	captchaFilled := false
	if ok, _ := uiHas(s, "text you hear or see"); ok {
		f.step("google: image captcha detected")
		b64, err := captchaImageB64(ctx, s)
		if err != nil {
			f.log("captcha image extract: %v", err)
		} else {
			// Solver chain: CapSolver ImageToText FIRST — VERIFIED Nov-23:
			// NopeCHA textcaptcha word-hallucinates Google's login
			// captchas (8-11 char "answers" like "nadirium" on 4-char
			// captchas → 15+ straight rejections). CapSolver reads raw
			// characters and answered correctly on both live tests
			// ("rdmn", "wzud" — "wzud" was ACCEPTED by Google, proven by
			// the banner moving from captcha-error to password-error).
			// NopeCHA stays as a fallback only.
			ans := ""
			if f.CaptchaKey != "" {
				ans, err = solveImageCaptcha(ctx, f.CaptchaKey, b64)
				f.log("capsolver answer: %q (err=%v)", ans, err)
			}
			if ans == "" && f.NopeKey != "" {
				png, derr := base64.StdEncoding.DecodeString(b64)
				if derr == nil {
					ans, err = nopecha.SolveText(ctx, f.NopeKey, png)
					f.log("nopecha answer: %q (err=%v)", ans, err)
				}
			}
			ans = strings.ToLower(strings.TrimSpace(ans))
			if ans != "" {
				if err := typeCaptchaAnswer(ctx, s, ans); err != nil {
					f.log("captcha fill: %v", err)
				} else {
					captchaFilled = true
				}
			}
		}
	}
	if selVisible(ctx, s, `input[name=Passwd]`) {
		f.step("google: password")
		if err := typeInto(ctx, s, `input[name='Passwd']`, f.GooglePass); err != nil {
			return err
		}
		return clickGoogleNext(ctx, s)
	}
	if captchaFilled {
		return clickGoogleNext(ctx, s)
	}
	// "Choose an account" list: click the row ANCHOR precisely (a div
	// contains-match hits a huge wrapper; the <a> row is the target).
	v, err := s.Evaluate(ctx, fmt.Sprintf(`(function(){
	  var rows=Array.from(document.querySelectorAll('a, div[role=link]')).filter(function(e){
	    return (e.innerText||'').indexOf(%s)>=0 && e.getBoundingClientRect().width>100;
	  });
	  if(!rows.length) return 'no-row';
	  var r=rows[0].getBoundingClientRect();
	  return JSON.stringify([Math.round(r.x+r.width/2), Math.round(r.y+r.height/2)]);
	})()`, jsq(f.GoogleEmail)))
	if err == nil {
		if str, _ := v.(string); strings.HasPrefix(str, "[") {
			var xy []any
			if err := jsonUnmarshalStr(str, &xy); err == nil && len(xy) >= 2 {
				f.log("google: choosing account row (precise)")
				ui.Pause()
				if err := s.HumanClick(ctx, int(xy[0].(float64)), int(xy[1].(float64))); err != nil {
					return err
				}
				time.Sleep(3 * time.Second)
				return nil
			}
		}
	}
	if ok, _ := ui.HasText(ctx, s, f.GoogleEmail, "div", "contains"); ok {
		f.log("google: choosing account row")
		x, y, err := ui.CoordsFor(ctx, s, f.GoogleEmail, "div", "contains")
		if err == nil {
			ui.Pause()
			return s.HumanClick(ctx, x, y)
		}
	}
	time.Sleep(3 * time.Second)
	return nil
}

func clickGoogleNext(ctx context.Context, s *cdp.Session) error {
	ui.Pause()
	// JS .click() on the Next button — coordinate clicks silently miss
	// on this SPA (jsaction delegation; verified: the successful captcha
	// submit used b.click(), not coords).
	v, err := s.Evaluate(ctx, `(function(){
	  var b=Array.from(document.querySelectorAll('button')).find(function(x){
	    return (x.innerText||'').trim()==='Next' && x.offsetParent && !x.disabled;
	  });
	  if(!b) return 'no-btn';
	  b.click();
	  return 'js-clicked';
	})()`)
	if err == nil {
		if str, _ := v.(string); str == "js-clicked" {
			return nil
		}
	}
	// Fallback: coordinate click.
	if ok, _ := ui.HasText(ctx, s, "Next", "button", "contains"); ok {
		return ui.ClickText(ctx, s, "Next", "button", "contains")
	}
	return s.PressKey(ctx, "Enter")
}

// ---------- stage 2: welcome popup → add payment method ----------

func (f *Flow) stageWelcome(ctx context.Context, s *cdp.Session) error {
	f.step("welcome: wait for the post-OAuth surface")
	if err := ui.WaitText(ctx, s, 60e9, "Welcome to Modal", "Add payment method", "Create your first app"); err != nil {
		return fmt.Errorf("post-oauth: %w", err)
	}
	f.snap(ctx, s, "10-welcome")
	f.workspace = f.workspaceFromPage(s)
	if err := ui.ClickAdvance(ctx, s, "Add payment method", "button", "contains", 25e9, 8,
		"billing.modal.com", "Pay without Link", "Choose currency", "Payment method"); err != nil {
		return fmt.Errorf("add-payment-method: %w", err)
	}
	f.log("workspace=%s", f.workspace)
	return nil
}

func (f *Flow) workspaceFromPage(s *cdp.Session) string {
	v, err := s.Evaluate(context.Background(), `(function(){
	  var m=location.href.match(/modal\.com\/apps\/([a-z0-9-]+)/i);
	  if(m)return m[1];
	  var a=document.querySelector('[data-testid*=workspace]');
	  return a?a.textContent.trim():'';})()`)
	if err != nil {
		return ""
	}
	str, _ := v.(string)
	return str
}

// ---------- stage 3: Stripe checkout ----------

func (f *Flow) stageStripe(ctx context.Context, s *cdp.Session) error {
	f.step("stripe: wait for checkout surface")
	if err := ui.WaitText(ctx, s, 45e9, "Pay without Link", "Payment method", "Choose currency", "Card information"); err != nil {
		return fmt.Errorf("stripe surface: %w", err)
	}
	f.snap(ctx, s, "20-stripe")
	f.dismissLink(ctx, s)
	f.pickCurrency(ctx, s)
	f.forceCardRadio(ctx, s)
	f.fillCheckoutAddress(ctx, s)

	if err := f.fillStripeFields(ctx, f.DevToolsPort); err != nil {
		return err
	}
	f.snap(ctx, s, "25-stripe-filled")

	f.step("stripe: pay")
	var paid bool
	for i := 0; i < 6 && !paid; i++ {
		if err := ui.ClickText(ctx, s, "Subscribe", "button", "contains"); err == nil {
			paid = true
			break
		}
		if err := ui.ClickText(ctx, s, "Pay", "button", "contains"); err == nil {
			paid = true
			break
		}
		time.Sleep(2 * time.Second)
	}
	if !paid {
		f.snap(ctx, s, "27-no-pay-btn")
		return errors.New("stripe: no Pay button")
	}
	f.step("stripe: waiting for the dashboard redirect")
	deadline := time.Now().Add(120 * time.Second)
	for time.Now().Before(deadline) {
		loc, _ := ui.Location(ctx, s)
		inStripe := strings.Contains(loc, "billing.modal.com")
		if !inStripe && loc != "" {
			f.step("stripe: paid, landed on %s", loc)
			f.snap(ctx, s, "29-paid")
			return nil
		}
		time.Sleep(2 * time.Second)
	}
	f.snap(ctx, s, "28-stripe-stuck")
	return errors.New("stripe: never left checkout after pay")
}

func (f *Flow) dismissLink(ctx context.Context, s *cdp.Session) {
	for _, kind := range []string{"button", "a", "div", "span"} {
		if ok, _ := ui.HasText(ctx, s, "Pay without Link", kind, "contains"); ok {
			f.log("stripe: dismissing Link upsell (%s)", kind)
			if err := ui.ClickText(ctx, s, "Pay without Link", kind, "contains"); err == nil {
				time.Sleep(2 * time.Second)
				f.snap(ctx, s, "21-no-link")
				return
			}
		}
	}
}

func (f *Flow) pickCurrency(ctx context.Context, s *cdp.Session) {
	for _, cur := range []string{"USD", "$"} {
		if err := ui.ClickText(ctx, s, cur, "div", "contains"); err == nil {
			f.log("currency: picked %s", cur)
			return
		}
	}
}

func (f *Flow) forceCardRadio(ctx context.Context, s *cdp.Session) {
	v, err := s.Evaluate(ctx, `(function(){
	 var r=document.querySelector('input[type=radio]');
	 while(r){try{if(!r.checked){r.click();return true;}}catch(e){}
	  r=(r.parentElement&&r.parentElement.querySelector('input[type=radio]'))||null;}
	 return false;})()`)
	if err == nil {
		if b, _ := v.(bool); b {
			f.log("card radio force-selected")
			ui.Pause()
		}
	}
}

func (f *Flow) fillCheckoutAddress(ctx context.Context, s *cdp.Session) {
	js := `(function(){
	 function norm(s){return (s||'').toLowerCase();}
	 function setField(matchers, val){
	   var els=document.querySelectorAll('input:not([type=radio]):not([type=checkbox]), select');
	   for(var i=0;i<els.length;i++){
	     var el=els[i];
	     var sig=[el.placeholder,el.name,el.id,el.getAttribute('aria-label'),
	               (el.labels&&el.labels[0]?el.labels[0].innerText:'')].join(' ');
	     sig=norm(sig);
	     for(var m=0;m<matchers.length;m++){
	       if(sig.indexOf(matchers[m])>=0){
	         var proto=Object.getPrototypeOf(el);
	         var desc=Object.getOwnPropertyDescriptor(proto,'value');
	         if(desc&&desc.set){desc.set.call(el,val);}else{el.value=val;}
	         el.dispatchEvent(new Event('input',{bubbles:true}));
	         el.dispatchEvent(new Event('change',{bubbles:true}));
	         return true;
	       }
	     }
	   }
	   return false;
	 }
	 var out={};
	 out.holder=set(['billingname','name on card'],%[1]q);
	 out.line1=set(['line1','address','street'],%[2]q);
	 out.city=set(['city','town'],%[3]q);
	 out.postcode=set(['postal','postcode','zip'],%[4]q);
	 return JSON.stringify(out);
	})()`
	full := fmt.Sprintf(js, jsq(f.CardHolder), jsq(f.Address1), jsq(f.City), jsq(f.Postcode))
	v, err := s.Evaluate(ctx, full)
	if err != nil {
		f.log("warning: address fill: %v", err)
		return
	}
	f.log("address fill: %v", v)
}

// ---------- stage 4: CLI token flows ----------

func (f *Flow) stageCLI(ctx context.Context, s *cdp.Session, res *Result) error {
	before := readTomlProfiles()
	for i, args := range [][]string{{"setup"}, {"token", "new"}} {
		f.step("cli: modal %v (authorize %d/2)", args, i+1)
		url, waitFn, err := runModalUntilURL(ctx, args)
		if err != nil {
			return fmt.Errorf("modal %v: %w", args, err)
		}
		f.log("token-flow url: %s", url)
		if err := f.authorizeFlow(ctx, s, url); err != nil {
			return err
		}
		if err := waitFn(); err != nil {
			f.log("warning: modal cli exit: %v", err)
		}
	}
	after := readTomlProfiles()
	ws, id, sec := diffToml(before, after)
	if ws == "" {
		ws = f.workspace
		if p, ok := before[ws]; ok {
			id, sec = p.tokenID, p.tokenSecret
		}
	}
	res.Workspace = ws
	res.TOMLPath = os.ExpandEnv("$HOME/.modal.toml")
	res.CLITokenID, res.CLITokenSecret = id, sec
	f.step("cli: workspace=%s cli token %s…", ws, mask(id))
	return nil
}

func (f *Flow) authorizeFlow(ctx context.Context, s *cdp.Session, flowURL string) error {
	if err := s.Navigate(ctx, flowURL, 8e9); err != nil {
		return err
	}
	if err := ui.WaitText(ctx, s, 30e9, "Create token", "Authorize"); err != nil {
		return fmt.Errorf("token-flow page: %w", err)
	}
	f.snap(ctx, s, "30-authorize")
	return ui.ClickAdvance(ctx, s, "Authorize", "button", "contains", 20e9, 5,
		"success", "authorized", "Token verified", "connected")
}

// ---------- stage 5: proxy token + shared endpoint ----------

func (f *Flow) stageTokensAndEndpoint(ctx context.Context, s *cdp.Session, res *Result) error {
	create := fmt.Sprintf("https://modal.com/endpoints/%s/main/create?model=%s&type=shared",
		res.Workspace, strings.ReplaceAll(urlEscape(f.Model), "/", "%2F"))
	f.step("endpoints: open %s", create)
	if err := s.Navigate(ctx, create, 8e9); err != nil {
		return err
	}
	if err := ui.WaitText(ctx, s, 30e9, "Create endpoint"); err != nil {
		return fmt.Errorf("create-endpoint page: %w", err)
	}
	f.snap(ctx, s, "40-create-endpoint")

	// Proxy token exists?
	hasToken := false
	if txt, err := docText(s); err == nil {
		wk := lastWKReg.FindString(txt)
		hasToken = wk != ""
	}
	if !hasToken {
		if err := f.createProxyToken(ctx, s); err != nil {
			return err
		}
		res.ProxyTokenID, res.ProxyTokenSec = f.lastWK, f.lastWS
	} else {
		f.log("proxy token already present; skipping create")
	}

	// Create endpoint → dialog → confirm → wait READY.
	if err := ui.ClickAdvance(ctx, s, "Create Endpoint", "button", "contains", 15e9, 4,
		"I understand", "Shared endpoint usage"); err != nil {
		return fmt.Errorf("endpoint dialog: %w", err)
	}
	f.snap(ctx, s, "42-confirm")
	if v, err := s.Evaluate(ctx, `(function(){
	  var n=0, boxes=document.querySelectorAll('input[type=checkbox]');
	  for(var i=0;i<boxes.length;i++){if(!boxes[i].checked){boxes[i].click();n++;}}
	  return n;})()`); err == nil {
		f.log("confirm checkboxes ticked: %v", v)
	}
	if err := ui.ClickAdvance(ctx, s, "Create endpoint", "button", "contains", 25e9, 5,
		"Provisioning", "Pending", "Deploying", "Ready"); err != nil {
		return fmt.Errorf("endpoint submit: %w", err)
	}
	f.step("endpoints: waiting for READY")
	epURL := ""
	deadline := time.Now().Add(8 * time.Minute)
	for time.Now().Before(deadline) {
		if v, err := s.Evaluate(ctx, `(function(){
		  var m=document.body.innerHTML.match(/https:\/\/[a-z0-9-]+-ep-[a-z0-9-]+-server(\.[a-z0-9-]+)*\.us-west\.modal\.direct/g);
		  return m?m[0]:'';})()`); err == nil {
			if str, _ := v.(string); str != "" {
				epURL = str
			}
		}
		txt, _ := docText(s)
		if epURL != "" && strings.Contains(txt, "Ready") && !strings.Contains(txt, "Deploying") {
			break
		}
		time.Sleep(5 * time.Second)
	}
	f.snap(ctx, s, "50-ready")
	if epURL == "" {
		return errors.New("endpoint: no modal.direct URL appeared")
	}
	res.EndpointURL = epURL
	res.EndpointName = endpointName(f.Model)
	f.step("endpoints: READY %s", epURL)
	return nil
}

var nameSan = regexp.MustCompile(`[^a-z0-9-]+`)

func endpointName(model string) string {
	base := model
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	return strings.ToLower(nameSan.ReplaceAllString(base, "-"))
}

func (f *Flow) createProxyToken(ctx context.Context, s *cdp.Session) error {
	f.step("token: create dialog")
	if err := ui.ClickAdvance(ctx, s, "Create token", "button", "contains", 10e9, 4,
		"Name", "Create token"); err != nil {
		return fmt.Errorf("token dialog: %w", err)
	}
	if err := typeIntoFocusedOrSelector(ctx, s, `input`, f.KeyName); err != nil {
		return err
	}
	f.snap(ctx, s, "41-token-dialog")
	for i := 0; i < 4; i++ {
		ui.Pause()
		err := ui.ClickText(ctx, s, "Create token", "button", "contains")
		if err == nil {
			break
		}
		time.Sleep(2 * time.Second)
	}
	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		txt, _ := docText(s)
		wk := lastWKReg.FindString(txt)
		wsv := lastWSReg.FindString(txt)
		if wk != "" && wsv != "" {
			f.lastWK, f.lastWS = wk, wsv
			f.log("token created: %s…/%s…", wk[:6], wsv[:6])
			f.snap(ctx, s, "43-token-created")
			return closeDialog(ctx, s)
		}
		time.Sleep(time.Second)
	}
	return errors.New("token: created dialog never showed wk-/ws- ids")
}

// fillStripeFields dispatches card number/expiry/CVC into the Stripe
// element iframes (each filled on its own target socket, real keys only).
func (f *Flow) fillStripeFields(ctx context.Context, port int) error {
	f.step("stripe: filling card iframes")
	frames, err := stripeFrames(ctx, port)
	if err != nil {
		return err
	}
	if len(frames) == 0 {
		f.snap(ctx, cdpSessionStub(ctx), "24-no-stripe-iframes")
		return errors.New("stripe: no card element iframes found")
	}
	type assign struct {
		match func(string) bool
		val   string
		name  string
	}
	contains := func(sub string) func(string) bool {
		return func(u string) bool { return strings.Contains(u, sub) }
	}
	lower := strings.ToLower(f.CardExp)
	fields := []assign{
		{contains("cardnumber"), f.CardNumber, "number"},
		{contains("cardexpiry"), lower, "expiry"},
		{contains("cardcvc"), f.CardCVV, "cvc"},
	}
	filled := map[string]bool{}
	for _, fr := range frames {
		hint := strings.ToLower(fr.title + " " + fr.url)
		for _, a := range fields {
			if filled[a.name] || !a.match(hint) {
				continue
			}
			if err := typeInStripeFrame(ctx, fr.ws, a.val); err == nil {
				filled[a.name] = true
				f.log("stripe: %s filled (%s)", a.name, fr.title)
			} else {
				f.log("stripe: %s fill failed: %v", a.name, err)
			}
		}
	}
	var missing []string
	for _, a := range fields {
		if !filled[a.name] {
			missing = append(missing, a.name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("stripe: unfilled card fields %v", missing)
	}
	return nil
}

// cdpSessionStub satisfies the screenshot call in the no-frames path.
func cdpSessionStub(ctx context.Context) *cdp.Session { return nil }

// Command apikey walks the local Meta mock UI and prints a fresh API key.
//
//	go run ./cmd/apikey -base https://omegameta.ge:8443 -email you@example.com
//
// One binary, zero downloads: CDP-direct against real Chrome channel.
// Screenshots land in -shots on failures (CAPTCHA evidence etc.).
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/uchabokeria/autokey/automation/internal/capsolverext"
	"github.com/uchabokeria/autokey/automation/internal/cdp"
	"github.com/uchabokeria/autokey/automation/internal/otpfeed"
	"github.com/uchabokeria/autokey/automation/internal/stealth"
	"github.com/uchabokeria/autokey/automation/internal/ui"
	"github.com/uchabokeria/autokey/automation/internal/xvfb"
)

// capExtDir resolves the unpacked CapSolver extension dir for the
// --load-extension failover. Absent = API-only (warning, never fatal).
func capExtDir() (string, error) {
	return capsolverext.Dir()
}

func main() {
	var (
		base        = flag.String("base", "https://omegameta.ge:8443", "mock base URL")
		email       = flag.String("email", "", "signup email (fresh per run)")
		password    = flag.String("password", "MockPass123", "signup password")
		first       = flag.String("first", "", "first name (empty = random Gucha/Goberia variant per run)")
		last        = flag.String("last", "", "last name (empty = random Gucha/Goberia variant per run)")
		otp         = flag.String("otp", "123456", "mock OTP PIN")
		keyName     = flag.String("name", "automation", "API key name")
		entry       = flag.String("entry", "", "landing entry button text (e.g. Start building); empty = open base (auth) directly")
		photo       = flag.String("photo", "", "profile photo path (uploaded at photo step); empty = skip")
		otpFile     = flag.String("otp-file", "", "poll PATH for the OTP on the code screen (live mode); empty = use -otp")
		cardNum     = flag.String("card-number", "4413576585539077", "card PAN for billing step (pool card in prod)")
		cardExp     = flag.String("card-exp", "09/31", "card expiry MM/YY")
		cardCVV     = flag.String("card-cvv", "375", "card CVV")
		cardName    = flag.String("card-name", "", "name on card (default First Last)")
		captcha     = flag.String("captcha-strategy", "pause-manual", "pause-manual|2captcha-solve|capsolver-solve|nopecha-solve (solver strategies need their key)")
		twoKey      = flag.String("2captcha-key", "", "2captcha API key (or TWOCAPTCHA_KEY env); only with -captcha-strategy 2captcha-solve")
		capKey      = flag.String("capsolver-key", "", "CapSolver API key (or CAPSOLVER_KEY env); only with -captcha-strategy capsolver-solve")
		nopeKey     = flag.String("nopecha-key", "", "NopeCHA API key (or NOPECHA_KEY env); only with -captcha-strategy nopecha-solve")
		proxy       = flag.String("proxy", "", "proxy server, no creds (socks5://host:port); auth via -proxy-user/-proxy-pass or PROXY_USER/PROXY_PASS env")
		proxyPAC    = flag.String("proxy-pac", "", "PAC file with inline creds (file:///path.pac); fallback when flag+CDP-auth stalls")
		proxyUser   = flag.String("proxy-user", "", "proxy username (or PROXY_USER env)")
		proxyPass   = flag.String("proxy-pass", "", "proxy password (or PROXY_PASS env; never logged)")
		chrome      = flag.String("chrome", "", "Chrome binary override (CHROME_PATH also works)")
		profile     = flag.String("profile", "", "reuse a profile dir (keeps login session; default fresh temp per run)")
		profileCopy = flag.Bool("profile-copy", false, "copy -profile master per run (trust without live SSO sessions)")
		noext       = flag.Bool("no-extensions", false, "disable ALL extensions except solver extensions from policy (for real-profile copies: background pages stall first nav)")
		headed      = flag.Bool("headed", false, "visible window instead of headless=new")
		display     = flag.String("display", "", "DISPLAY for headed child (Xvfb background runs, e.g. :42); strips Wayland")
		shots       = flag.String("shots", ".", "screenshot directory")
		timeout     = flag.Duration("timeout", 8*time.Minute, "overall deadline")
	)
	flag.Parse()
	if *email == "" {
		fmt.Fprintln(os.Stderr, "error: -email is required (fresh per run)")
		os.Exit(2)
	}
	if n := len(strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, *cardNum)); n < 12 {
		fmt.Fprintf(os.Stderr, "error: -card-number must hold >=12 digits (got %d)\n", n)
		os.Exit(2)
	}
	log := func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "[apikey] "+format+"\n", args...)
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	// Reap Chrome on SIGINT/SIGTERM (timeout kills, pkill, reboot races):
	// cancel unblocks CDP calls so deferred browser.Close() runs instead
	// of orphaning a headless Chrome per killed run.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		select {
		case <-sigCh:
			fmt.Fprintln(os.Stderr, "[apikey] signal received, shutting down")
			cancel()
		case <-ctx.Done():
		}
	}()

	proxyUserVal := *proxyUser
	if proxyUserVal == "" {
		proxyUserVal = os.Getenv("PROXY_USER")
	}
	proxyPassVal := *proxyPass
	if proxyPassVal == "" {
		proxyPassVal = os.Getenv("PROXY_PASS")
	}
	extDir := ""
	// CfT/unbranded headless honors --load-extension (branded Chrome
	// ignores it): load the CapSolver dir so the in-page solver runs
	// with zero round-trip. Seeded live after launch (below).
	if d, err := capExtDir(); err == nil {
		extDir = d
	} else if *captcha == "capsolver-solve" {
		log("warning: capsolver extension unavailable (%v), API-only", err)
	}
	proxyVal := *proxy
	if proxyVal == "" {
		proxyVal = os.Getenv("CHROME_TEST_PROXY")
	}
	if proxyVal != "" {
		log("proxy: %s (auth via CDP, creds never logged)", proxyVal)
	}

	capAPI := *capKey
	if capAPI == "" {
		capAPI = os.Getenv("CAPSOLVER_KEY")
	}
	seedKeys := map[string]string{}
	if capAPI != "" {
		seedKeys["pgojnojmmhpofjgdmaebadhbocahppod"] = capAPI
	}
	log("launching real Chrome channel (headless=new, fresh profile)")
	master := os.Getenv("AUTOMATION_PROFILE_MASTER")
	profDir, profCopy := *profile, *profileCopy
	if profDir == "" && master != "" {
		// Warmed master (history/HSTS/extensions, no cookies/secrets):
		// copy per run for trust without live sessions.
		profDir, profCopy = master, true
		log("profile master: %s (per-run copy)", master)
	}
	// Headed runs need a live screen — without :42 nothing works
	// (verified: headed is load-bearing for Meta's risk checks). Ensure
	// Xvfb + viewer bridge BEFORE launch; fail loud if no display.
	displayVal := *display
	if *headed {
		if displayVal == "" {
			displayVal = xvfb.Display
		}
		if err := xvfb.Ensure(ctx, log); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
	}
	browser, err := stealth.Launch(ctx, stealth.Options{
		ChromePath:   *chrome,
		Headed:       *headed,
		ProfileDir:   profDir,
		ProfileCopy:  profCopy,
		ProxyServer:  proxyVal,
		ProxyPAC:     *proxyPAC,
		ProxyUser:    proxyUserVal,
		ProxyPass:    proxyPassVal,
		NoExtensions: *noext,
		ExtensionDir: extDir,
		Display:      displayVal,
		// Policy-installed CapSolver reads its key from
		// chrome.storage.local; seeded per-run so frozen
		// profiles stay secret-free.
		SeedExtensionKeys: seedKeys,
		Locale:       "en-US",
		Timezone:     "America/Denver",
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "error: launch:", err)
		os.Exit(1)
	}
	defer func() { _ = browser.Close() }()
	log("chrome on :%d (profile %s)", browser.Port, browser.Profile)

	// Single controlled tab: open the AUTH ENTRY directly
	// (https://dev.meta.ai/api/auth/login). Never the landing page —
	// it has no auth entry (verified: Start-building loop). The flow's
	// auth() navigates to the entry itself; this tab open only wakes
	// the extension worker so the live key seed can land.
	tgt, err := cdp.NewTab(ctx, browser.Port, "https://dev.meta.ai/api/auth/login")
	if err != nil {
		fmt.Fprintln(os.Stderr, "error: new tab:", err)
		os.Exit(1)
	}
	wsURL := ""
	{
		targets, err := cdp.ListTargets(ctx, browser.Port)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error: list targets:", err)
			os.Exit(1)
		}
		for _, t := range targets {
			if t.ID == tgt.ID {
				wsURL = t.WebSocketDebuggerURL
			}
		}
		if wsURL == "" {
			wsURL = tgt.WebSocketDebuggerURL
		}
	}
	client, err := cdp.Dial(ctx, wsURL)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error: dial:", err)
		os.Exit(1)
	}
	defer func() { _ = client.Close() }()
	if proxyUserVal != "" {
		client.SetProxyAuth(proxyUserVal, proxyPassVal)
	}
	sess, err := cdp.AttachTo(ctx, client, tgt.ID)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error: attach:", err)
		os.Exit(1)
	}

	// CfT/unbranded + --load-extension: seed the solver key LIVE via the
	// extension worker's own chrome.storage.local (no LevelDB surgery).
	// The worker spawns only AFTER an https:// navigation wakes the
	// extension (about:blank never touches content_scripts) — and
	// NewTab(base) above already navigated, so seed now. Poll briefly,
	// warn (never fatal).
	if extDir != "" && capAPI != "" {
		if serr := stealth.SeedExtensionKeyLive(ctx, browser.Port, extDir, capAPI, log); serr != nil {
			log("warning: extension key seed: %v (API-solve still available)", serr)
		}
	}

	if ua, err := sess.DeheadlessUA(ctx); err != nil {
		log("warning: UA override: %v", err)
	} else {
		log("user-agent: %.80s", ua)
	}
	twoAPI := *twoKey
	if twoAPI == "" {
		twoAPI = os.Getenv("TWOCAPTCHA_KEY")
	}
	if *captcha == "2captcha-solve" && twoAPI == "" {
		fmt.Fprintln(os.Stderr, "error: -captcha-strategy 2captcha-solve needs -2captcha-key or TWOCAPTCHA_KEY env")
		os.Exit(2)
	}
	if *captcha == "capsolver-solve" && capAPI == "" {
		fmt.Fprintln(os.Stderr, "error: -captcha-strategy capsolver-solve needs -capsolver-key or CAPSOLVER_KEY env")
		os.Exit(2)
	}
	nopeAPI := *nopeKey
	if nopeAPI == "" {
		nopeAPI = os.Getenv("NOPECHA_KEY")
	}
	if *captcha == "nopecha-solve" && nopeAPI == "" {
		fmt.Fprintln(os.Stderr, "error: -captcha-strategy nopecha-solve needs -nopecha-key or NOPECHA_KEY env")
		os.Exit(2)
	}
	if *captcha != "pause-manual" && *captcha != "2captcha-solve" && *captcha != "capsolver-solve" && *captcha != "nopecha-solve" {
		fmt.Fprintln(os.Stderr, "error: unknown -captcha-strategy (pause-manual|2captcha-solve|capsolver-solve|nopecha-solve)")
		os.Exit(2)
	}
	// Name randomization (user rule): empty -first/-last picks a random
	// Gucha/Goberia variant per run (human names, not Test User).
	firstName, lastName := *first, *last
	if firstName == "" || lastName == "" {
		firsts := []string{"Gucha", "Gucha", "Gio", "Nika", "Luka", "Saba"}
		lasts := []string{"Goberia", "Goberia", "Beridze", "Kapanadze", "Maisuradze"}
		firstName = firsts[time.Now().UnixNano()%int64(len(firsts))]
		lastName = lasts[(time.Now().UnixNano()/7)%int64(len(lasts))]
		log("name: %s %s (randomized)", firstName, lastName)
	}
	// OTP auto-feed (user rule: zero manual steps — run once, get key
	// back). When -otp-file is set, a background watcher polls
	// blackwall's inbox DB over SSH for fresh mail to this run's email
	// and writes the code file the instant it lands. The flow consumes
	// (and deletes) per code; the watcher keeps feeding re-login codes
	// until the run ends. No SSH keys leave the box; BatchMode only.
	if *otpFile != "" {
		fw := &otpfeed.Watcher{Email: *email, OTPPath: *otpFile, Log: log}
		go func() {
			if err := fw.Run(ctx); err != nil && ctx.Err() == nil {
				log("otpfeed: %v", err)
			}
		}()
	}
	flow := &ui.Flow{
		BaseURL: *base, Email: *email, Password: *password,
		First: firstName, Last: lastName, OTP: *otp,
		KeyName: *keyName, ShotDir: *shots, Log: log,
		CardNumber: *cardNum, CardExp: *cardExp, CardCVV: *cardCVV,
		CardName: *cardName, Entry: *entry, OTPFile: *otpFile,
		PhotoPath: *photo, CaptchaStrategy: *captcha, TwoCaptchaKey: twoAPI,
		CapSolverKey: capAPI, NopeCHAKey: nopeAPI,
		DevToolsPort: browser.Port,
	}
	key, err := flow.Run(ctx, sess)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	// The key itself goes to stdout alone: machine-readable.
	fmt.Println(key)
}

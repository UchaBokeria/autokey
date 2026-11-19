// Command modalkey runs the FULL modal.com journey in one go:
//
//	signup (Google auth) → onboarding → Stripe card → dashboard →
//	modal setup / modal token new (CLI token flow) → proxy token "dev" →
//	shared endpoint → READY → JSON receipt on stdout + row in the DB.
//
// Nothing manual: one binary, one run, zero clicks.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/uchabokeria/autokey/automation/internal/cdp"
	"github.com/uchabokeria/autokey/automation/internal/modal"
	"github.com/uchabokeria/autokey/automation/internal/stealth"
	"github.com/uchabokeria/autokey/automation/internal/xvfb"
)

func main() {
	var (
		gEmail         = flag.String("google-email", "", "Google account email for Continue-with-Google")
		gPass          = flag.String("google-password", "", "Google account password (or GOOGLE_PASSWORD env)")
		name           = flag.String("name", "dev", "proxy token name in the dashboard")
		model          = flag.String("model", "deepseek-ai/DeepSeek-V4.1-Flash-1017", "shared-endpoint model")
		cardNum        = flag.String("card-number", "4596610215838036", "card PAN (Wise #2)")
		cardExp        = flag.String("card-exp", "03/29", "card expiry MM/YY")
		cardCVV        = flag.String("card-cvv", "655", "card CVV")
		addr1          = flag.String("addr1", "Halabyan 27", "billing street")
		city           = flag.String("city", "Yerevan", "billing city")
		zip            = flag.String("zip", "0038", "billing postcode")
		country        = flag.String("country", "Armenia", "billing country")
		dbPath         = flag.String("db", "/home/scriptkid/.autoApiKeys/autokey.db", "SQLite DB for the receipt")
		chrome         = flag.String("chrome", "", "Chrome binary override (CHROME_PATH also works)")
		profile        = flag.String("profile", "", "profile master dir (default AUTOMATION_PROFILE_MASTER)")
		headed         = flag.Bool("headed", true, "visible window (Xvfb :42)")
		display        = flag.String("display", "", "DISPLAY for headed child (default "+xvfb.Display+")")
		tz             = flag.String("tz", "Asia/Tbilisi", "timezone override (geo-consistent with the IP)")
		shots          = flag.String("shots", "/tmp/opencode/modal-shots", "screenshot directory")
		until          = flag.String("until", "done", "stop after stage: signup|stripe|cli|done (dev iterations)")
		timeout        = flag.Duration("timeout", 20*time.Minute, "overall deadline")
		phone          = flag.String("phone", "98791580", "verification phone digits (Armenia +374 assumed)")
		fivesimKey     = flag.String("fivesim-key", "", "5sim.net API key (or FIVESIM_KEY env) — fully-automatic SMS verification")
		smspoolKey     = flag.String("smspool-key", "", "smspool.net API key (or SMSPOOL_KEY env) — non-VoIP numbers, takes precedence")
		smspoolCountry = flag.String("smspool-country", "1", "SMSPool country id (1 = United States)")
		smspoolService = flag.String("smspool-service", "395", "SMSPool service id (395 = Google/Gmail)")
	)
	flag.Parse()
	if *gEmail == "" {
		fmt.Fprintln(os.Stderr, "error: -google-email is required")
		os.Exit(2)
	}
	if *gPass == "" {
		*gPass = os.Getenv("GOOGLE_PASSWORD")
	}
	if *gPass == "" {
		fmt.Fprintln(os.Stderr, "error: -google-password or GOOGLE_PASSWORD required")
		os.Exit(2)
	}
	log := func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "[modalkey] "+format+"\n", args...)
	}
	if *fivesimKey == "" {
		*fivesimKey = os.Getenv("FIVESIM_KEY")
	}
	if *smspoolKey == "" {
		*smspoolKey = os.Getenv("SMSPOOL_KEY")
	}
	capKey := os.Getenv("CAPSOLVER_KEY")
	nopeKey := os.Getenv("NOPECHA_KEY")
	_ = os.MkdirAll(*shots, 0o755)

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		select {
		case <-sigCh:
			log("signal received, shutting down")
			cancel()
		case <-ctx.Done():
		}
	}()

	// Headed is load-bearing (Meta-verified risk scoring); ensure Xvfb+VNC.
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

	master := *profile
	if master == "" {
		master = os.Getenv("AUTOMATION_PROFILE_MASTER")
	}
	copyProf := master != ""
	log("launching Chrome (master=%v)", master)
	browser, err := stealth.Launch(ctx, stealth.Options{
		ChromePath:  *chrome,
		Headed:      *headed,
		ProfileDir:  master,
		ProfileCopy: copyProf,
		Display:     displayVal,
		Locale:      "en-US",
		Timezone:    *tz,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "error: launch:", err)
		os.Exit(1)
	}
	defer func() { _ = browser.Close() }()
	log("chrome on :%d", browser.Port)

	tgt, err := cdp.NewTab(ctx, browser.Port, "about:blank")
	if err != nil {
		fmt.Fprintln(os.Stderr, "error: new tab:", err)
		os.Exit(1)
	}
	wsURL := ""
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
	client, err := cdp.Dial(ctx, wsURL)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error: dial:", err)
		os.Exit(1)
	}
	defer func() { _ = client.Close() }()
	sess, err := cdp.AttachTo(ctx, client, tgt.ID)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error: attach:", err)
		os.Exit(1)
	}

	flow := &modal.Flow{
		GoogleEmail: *gEmail,
		GooglePass:  *gPass,
		KeyName:     *name,
		CardNumber:  strings.ReplaceAll(*cardNum, " ", ""),
		CardExp:     *cardExp,
		CardCVV:     *cardCVV,
		// Card holder = the email's username (user rule: name matches
		// the Google-identity username, e.g. dev01@uchabokeria.space
		// → "dev01").
		CardHolder:     cardHolderFor(*gEmail),
		Address1:       *addr1,
		City:           *city,
		Postcode:       *zip,
		Country:        *country,
		Model:          *model,
		Until:          *until,
		ShotDir:        *shots,
		Log:            log,
		DevToolsPort:   browser.Port,
		CaptchaKey:     capKey,
		NopeKey:        nopeKey,
		Phone:          *phone,
		FiveSimKey:     *fivesimKey,
		SmsPoolKey:     *smspoolKey,
		SmsPoolCountry: *smspoolCountry,
		SmsPoolService: *smspoolService,
	}
	res, err := flow.Run(ctx, sess)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	out, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(out))

	// DB write is best-effort: the run's value is on stdout regardless.
	if err := saveReceipt(*dbPath, res); err != nil {
		log("warning: db save: %v", err)
	} else {
		log("receipt saved to %s", *dbPath)
	}
}

// cardHolderFor derives the card-holder name from the signup email's
// username part (user rule 2026-11-18).
func cardHolderFor(email string) string {
	u := email
	if i := strings.Index(u, "@"); i >= 0 {
		u = u[:i]
	}
	return u
}

// saveReceipt persists the run via the sqlite3 CLI (the automation
// module deliberately has no sqlite dependency; the root module owns
// the schema). Idempotent: table self-heals, rows append.
func saveReceipt(dbPath string, r *modal.Result) error {
	q := func(s string) string { return strings.ReplaceAll(s, "'", "''") }
	sql := fmt.Sprintf(`
PRAGMA busy_timeout=5000;
CREATE TABLE IF NOT EXISTS modal_keys(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  email TEXT NOT NULL,
  workspace TEXT NOT NULL,
  endpoint_name TEXT, endpoint_url TEXT,
  proxy_token_id TEXT, proxy_token_secret TEXT,
  cli_token_id TEXT, cli_token_secret TEXT,
  toml_path TEXT, model TEXT,
  created_at TEXT NOT NULL DEFAULT (datetime('now'))
);
INSERT INTO modal_keys(email, workspace, endpoint_name, endpoint_url,
  proxy_token_id, proxy_token_secret, cli_token_id, cli_token_secret,
  toml_path, model)
VALUES('%s','%s','%s','%s','%s','%s','%s','%s','%s','%s');`,
		q(r.Email), q(r.Workspace), q(r.EndpointName), q(r.EndpointURL),
		q(r.ProxyTokenID), q(r.ProxyTokenSec), q(r.CLITokenID), q(r.CLITokenSecret),
		q(r.TOMLPath), q(r.Model))
	return exec.Command("sqlite3", dbPath, sql).Run()
}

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
	"strings"
	"time"

	"github.com/uchabokeria/autokey/automation/internal/cdp"
	"github.com/uchabokeria/autokey/automation/internal/stealth"
	"github.com/uchabokeria/autokey/automation/internal/ui"
)

func main() {
	var (
		base     = flag.String("base", "https://omegameta.ge:8443", "mock base URL")
		email    = flag.String("email", "", "signup email (fresh per run)")
		password = flag.String("password", "MockPass123", "signup password")
		first    = flag.String("first", "Test", "first name")
		last     = flag.String("last", "User", "last name")
		otp      = flag.String("otp", "123456", "mock OTP PIN")
		keyName  = flag.String("name", "automation", "API key name")
		cardNum  = flag.String("card-number", "5167460676832706", "card PAN for billing step (pool card in prod)")
		cardExp  = flag.String("card-exp", "09/30", "card expiry MM/YY")
		cardCVV  = flag.String("card-cvv", "311", "card CVV")
		cardName = flag.String("card-name", "", "name on card (default First Last)")
		chrome   = flag.String("chrome", "", "Chrome binary override (CHROME_PATH also works)")
		headed   = flag.Bool("headed", false, "visible window instead of headless=new")
		shots    = flag.String("shots", ".", "screenshot directory")
		timeout  = flag.Duration("timeout", 8*time.Minute, "overall deadline")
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

	log("launching real Chrome channel (headless=new, fresh profile)")
	browser, err := stealth.Launch(ctx, stealth.Options{
		ChromePath: *chrome,
		Headed:     *headed,
		Locale:     "en-US",
		Timezone:   "America/New_York",
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "error: launch:", err)
		os.Exit(1)
	}
	defer func() { _ = browser.Close() }()
	log("chrome on :%d (profile %s)", browser.Port, browser.Profile)

	tgt, err := cdp.NewTab(ctx, browser.Port, *base+"/")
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
	sess, err := cdp.AttachTo(ctx, client, tgt.ID)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error: attach:", err)
		os.Exit(1)
	}

	flow := &ui.Flow{
		BaseURL: *base, Email: *email, Password: *password,
		First: *first, Last: *last, OTP: *otp,
		KeyName: *keyName, ShotDir: *shots, Log: log,
		CardNumber: *cardNum, CardExp: *cardExp, CardCVV: *cardCVV,
		CardName: *cardName,
	}
	key, err := flow.Run(ctx, sess)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	// The key itself goes to stdout alone: machine-readable.
	fmt.Println(key)
}

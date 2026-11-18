// Command gaux launches a long-lived automation Chrome (Xvfb-headed,
// persistent profile, no extensions) for auxiliary Google-account work —
// domain verification wizard, admin console, anything the daily Chrome's
// extension zoo breaks.
//
//	gaux -url https://workspace.google.com/...
//	# prints "port=NNNN ws=..." and stays alive until killed
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/uchabokeria/autokey/automation/internal/cdp"
	"github.com/uchabokeria/autokey/automation/internal/stealth"
	"github.com/uchabokeria/autokey/automation/internal/xvfb"
)

func main() {
	var (
		url     = flag.String("url", "about:blank", "initial tab URL")
		profile = flag.String("profile", "", "persistent profile dir (default ~/.autoApiKeys/gaux-profile)")
		display = flag.String("display", "", "DISPLAY (default :42)")
		port    = flag.Int("port", 0, "fixed DevTools port (default: random)")
	)
	flag.Parse()
	log := func(f string, a ...any) { fmt.Fprintf(os.Stderr, "[gaux] "+f+"\n", a...) }

	ctx := context.Background()
	if err := xvfb.Ensure(ctx, log); err != nil {
		fatal(err)
	}
	prof := *profile
	if prof == "" {
		home, _ := os.UserHomeDir()
		prof = home + "/.autoApiKeys/gaux-profile"
	}
	if err := os.MkdirAll(prof, 0o755); err != nil {
		fatal(err)
	}
	browser, err := stealth.Launch(ctx, stealth.Options{
		Headed:     true,
		ProfileDir: prof, // persistent: NO copy, session cookies survive restarts
		Display:    *display,
		Locale:     "en-US",
		Timezone:   "Asia/Tbilisi",
		RemotePort: *port,
	})
	if err != nil {
		fatal(err)
	}
	tgt, err := cdp.NewTab(ctx, browser.Port, *url)
	if err != nil {
		fatal(err)
	}
	fmt.Printf("port=%d tab=%s\n", browser.Port, tgt.ID)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	_ = browser.Close()
}

func fatal(err any) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

// Command solve-grid is the tight image-challenge loop: screenshot the
// challenge tab -> crop the grid -> NopeCHA classify -> click cells ->
// VERIFY, inside the ~2min challenge lifetime. 3 attempts max, then the
// caller refreshes and re-enters the captcha. Thin wrapper over the
// shared ui.GridSolveAttempt used by the Flow.
//
//	solve-grid -port 43845 -attach D239 -key NOPECHA_KEY -shots /tmp/opencode
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/uchabokeria/autokey/automation/internal/cdp"
	"github.com/uchabokeria/autokey/automation/internal/ui"
)

func main() {
	var (
		port   = flag.Int("port", 0, "Chrome DevTools port")
		attach = flag.String("attach", "", "attach to existing tab id prefix")
		key    = flag.String("key", "", "NopeCHA API key (or NOPECHA_KEY env)")
		shots  = flag.String("shots", ".", "screenshot directory")
	)
	flag.Parse()
	if *port == 0 || *attach == "" {
		fmt.Fprintln(os.Stderr, "error: -port and -attach required")
		os.Exit(2)
	}
	apiKey := *key
	if apiKey == "" {
		apiKey = os.Getenv("NOPECHA_KEY")
	}
	if apiKey == "" {
		fmt.Fprintln(os.Stderr, "error: -key or NOPECHA_KEY env required")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	targets, err := cdp.ListTargets(ctx, *port)
	if err != nil {
		fatal(err)
	}
	var ws, id string
	for _, t := range targets {
		if t.Type == "page" && len(t.ID) >= len(*attach) && t.ID[:len(*attach)] == *attach {
			ws, id = t.WebSocketDebuggerURL, t.ID
		}
	}
	if ws == "" {
		fatal(fmt.Errorf("no tab with prefix %s", *attach))
	}
	client, err := cdp.Dial(ctx, ws)
	if err != nil {
		fatal(err)
	}
	defer client.Close()
	sess, err := cdp.AttachTo(ctx, client, id)
	if err != nil {
		fatal(err)
	}

	for attempt := 1; attempt <= 3; attempt++ {
		fmt.Printf("attempt %d/3\n", attempt)
		if err := ui.GridSolveAttempt(ctx, sess, apiKey, *shots); err != nil {
			fmt.Println("attempt result:", err)
			time.Sleep(5 * time.Second)
			continue
		}
		fmt.Println("SOLVED")
		return
	}
	fmt.Fprintln(os.Stderr, "error: grid unsolved after 3 attempts (refresh + re-enter captcha, then retry)")
	os.Exit(1)
}

func fatal(v any) {
	fmt.Fprintln(os.Stderr, "error:", v)
	os.Exit(1)
}

// Command probe is an ad-hoc browser inspection tool: open a URL (or attach
// to a tab by id prefix), run JS snippets or take screenshots.
//
//	probe -port 9223 -url https://omegameta.ge:8443/ -js 'document.title'
//	probe -port 9223 -attach AB12 -js 'location.href' -shot /tmp/x.png
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/uchabokeria/autokey/automation/internal/cdp"
	"github.com/uchabokeria/autokey/automation/internal/ui"
)

func main() {
	var (
		port    = flag.Int("port", 9223, "Chrome DevTools port")
		url     = flag.String("url", "", "open fresh tab at URL")
		attach  = flag.String("attach", "", "attach to existing tab id prefix")
		js      = flag.String("js", "", "JS to evaluate (repeatable)")
		click   = flag.String("click", "", "click visible text (button kind, exact)")
		clickxy = flag.String("clickxy", "", "click at viewport coords X,Y")
		press   = flag.String("press", "", "press a key (Enter, Escape, Tab) via trusted CDP input")
		typ     = flag.String("type", "", "keyboard-type text into focused input")
		wt      = flag.String("waittext", "", "wait until body contains text")
		upload  = flag.String("upload", "", "set file input files: EXPR|PATH (EXPR = JS evaluating to <input type=file>)")
		shot    = flag.String("shot", "", "screenshot path")
		wait    = flag.Duration("wait", 8*time.Second, "settle wait")
	)
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	var tgtID, ws string
	if *attach != "" {
		targets, err := cdp.ListTargets(ctx, *port)
		if err != nil {
			fatal(err)
		}
		for _, t := range targets {
			if len(t.ID) >= len(*attach) && t.ID[:len(*attach)] == *attach {
				tgtID, ws = t.ID, t.WebSocketDebuggerURL
			}
		}
		if ws == "" {
			fatal(fmt.Errorf("no tab with prefix %s", *attach).Error())
		}
	} else {
		t, err := cdp.NewTab(ctx, *port, *url)
		if err != nil {
			fatal(err)
		}
		tgtID = t.ID
		targets, err := cdp.ListTargets(ctx, *port)
		if err != nil {
			fatal(err)
		}
		for _, x := range targets {
			if x.ID == tgtID {
				ws = x.WebSocketDebuggerURL
			}
		}
	}
	client, err := cdp.Dial(ctx, ws)
	if err != nil {
		fatal(err)
	}
	defer func() { _ = client.Close() }()
	sess, err := cdp.AttachTo(ctx, client, tgtID)
	if err != nil {
		fatal(err)
	}
	time.Sleep(*wait)
	if *clickxy != "" {
		var x, y int
		if _, err := fmt.Sscanf(*clickxy, "%d,%d", &x, &y); err != nil {
			fatal(fmt.Errorf("bad -clickxy %q (want X,Y): %w", *clickxy, err))
		}
		if err := sess.HoverClick(ctx, x, y); err != nil {
			fatal(err)
		}
		fmt.Println("clicked at:", x, y)
	}
	if *press != "" {
		if err := sess.PressKey(ctx, *press); err != nil {
			fatal(err)
		}
		fmt.Println("pressed:", *press)
	}
	if *click != "" {
		if err := ui.ClickText(ctx, sess, *click, "button", "exact"); err != nil {
			fatal(err)
		}
		fmt.Println("clicked:", *click)
	}
	if *typ != "" {
		for _, ch := range *typ {
			if err := sess.KeyPress(ctx, ch); err != nil {
				fatal(err)
			}
			time.Sleep(120 * time.Millisecond)
		}
		fmt.Println("typed:", *typ)
	}
	if *upload != "" {
		parts := strings.SplitN(*upload, "|", 2)
		if len(parts) != 2 {
			fatal(fmt.Errorf("bad -upload %q (want EXPR|PATH)", *upload).Error())
		}
		if err := sess.SetFileInputFiles(ctx, parts[0], []string{parts[1]}); err != nil {
			fatal(err)
		}
		fmt.Println("uploaded:", parts[1])
	}
	if *wt != "" {
		if err := ui.WaitText(ctx, sess, 30*time.Second, *wt); err != nil {
			fatal(err)
		}
		fmt.Println("found:", *wt)
	}
	if *js != "" {
		v, err := sess.Evaluate(ctx, *js)
		if err != nil {
			fatal(err)
		}
		fmt.Println(v)
	}
	if *shot != "" {
		if err := sess.Screenshot(ctx, *shot); err != nil {
			fatal(err)
		}
		fmt.Println("shot:", *shot)
	}
}

func fatal(v any) {
	fmt.Fprintln(os.Stderr, "error:", v)
	os.Exit(1)
}

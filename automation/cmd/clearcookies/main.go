// Command clearcookies wipes all browser cookies on a debug port.
//
//	clearcookies -port 45879
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/uchabokeria/autokey/automation/internal/cdp"
)

func main() {
	port := flag.Int("port", 0, "DevTools port")
	flag.Parse()
	ctx := context.Background()
	targets, err := cdp.ListTargets(ctx, *port)
	if err != nil {
		fatal(err)
	}
	var ws string
	for _, t := range targets {
		if t.Type == "page" {
			ws = t.WebSocketDebuggerURL
			break
		}
	}
	if ws == "" {
		fatal("no page target")
	}
	client, err := cdp.Dial(ctx, ws)
	if err != nil {
		fatal(err)
	}
	defer client.Close()
	if _, err := client.Call(ctx, "Network.clearBrowserCookies", map[string]any{}, ""); err != nil {
		fatal(err)
	}
	fmt.Println("cookies cleared")
}

func fatal(v any) {
	fmt.Fprintln(os.Stderr, "error:", v)
	os.Exit(1)
}

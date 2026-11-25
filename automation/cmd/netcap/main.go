// netcap attaches to a live tab, enables the Network domain WITH
// maxPostDataSize (plain Network.enable omits POST bodies from
// requestWillBeSent — the default enables in AttachTo are nil-param),
// and streams every matched request's method/URL/body to stdout while
// someone else (probe/oneshot) drives the page. Ground truth for "what
// did the server actually receive".
//
// Usage: netcap -port 36029 -attach <tabID-prefix> -for 4m -match signin -post
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/uchabokeria/autokey/automation/internal/cdp"
)

type reqEvent struct {
	RequestID string `json:"requestId"`
	Type      string `json:"type"`
	Request   struct {
		URL      string `json:"url"`
		Method   string `json:"method"`
		PostData string `json:"postData"`
		Headers  map[string]string `json:"headers"`
	} `json:"request"`
	Response struct {
		Status   int    `json:"status"`
		MimeType string `json:"mimeType"`
		URL      string `json:"url"`
	} `json:"response"`
}

type respBody struct {
	Body        string `json:"body"`
	Base64Enced bool   `json:"base64Encoded"`
}

func main() {
	port := flag.Int("port", 9223, "Chrome DevTools port")
	attach := flag.String("attach", "", "tab id (or prefix) to attach to")
	dur := flag.Duration("for", 4*time.Minute, "how long to stream")
	match := flag.String("match", "signin", "substring a request must match (empty = all)")
	postOnly := flag.Bool("post", true, "print only requests with a body or POST method")
	capResp := flag.Bool("resp", false, "capture response bodies (via getResponseBody after load finish)")
	respMax := flag.Int("respmax", 4000, "max response body chars to print")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), *dur+30*time.Second)
	defer cancel()

	targets, err := cdp.ListTargets(ctx, *port)
	if err != nil {
		fmt.Println("list targets:", err)
		os.Exit(1)
	}
	var tgt cdp.Target
	found := false
	for _, t := range targets {
		if strings.HasPrefix(t.ID, *attach) {
			tgt, found = t, true
			break
		}
	}
	if !found {
		fmt.Println("no target with prefix", *attach)
		os.Exit(1)
	}
	fmt.Printf("netcap: target %s (%s)\n", tgt.ID[:8], tgt.URL[:min(60, len(tgt.URL))])

	client, err := cdp.Dial(ctx, tgt.WebSocketDebuggerURL)
	if err != nil {
		fmt.Println("dial:", err)
		os.Exit(1)
	}
	// Own session over the SAME browser-level ws, so enabling Network
	// here cannot clash with other attached tools' sessions.
	sess, err := cdp.AttachTo(ctx, client, tgt.ID)
	if err != nil {
		fmt.Println("attach:", err)
		os.Exit(1)
	}
	// Re-enable Network WITH maxPostDataSize so requestWillBeSent
	// carries request.postData. (AttachTo's enables are nil-param.)
	if _, err := sess.Call(ctx, "Network.enable", map[string]any{
		"maxTotalBufferSize": 1 << 20,
		"maxResourceBufferSize": 1 << 20,
		"maxPostDataSize": 1 << 20,
	}); err != nil {
		fmt.Println("Network.enable(maxPostDataSize):", err)
		os.Exit(1)
	}
	fmt.Println("netcap: ARMED (postData on). streaming", *dur)

	seen := map[string]bool{}
	deadline := time.Now().Add(*dur)
	fmt.Println("netcap: READY")
	for time.Now().Before(deadline) {
		for _, ev := range client.Events() {
			if !strings.HasPrefix(ev.Method, "Network.") {
				continue
			}
			var re reqEvent
			if err := json.Unmarshal(ev.Params, &re); err != nil {
				continue
			}
			switch ev.Method {
			case "Network.requestWillBeSent":
				key := "S:" + re.RequestID + ":" + re.Request.URL + ":" + re.Request.Method
				if seen[key] {
					continue
				}
				seen[key] = true
				if *match != "" && !strings.Contains(re.Request.URL, *match) {
					continue
				}
				if *postOnly && re.Request.PostData == "" && re.Request.Method != "POST" {
					continue
				}
				fmt.Printf("\n[%s] --> %s %s %s\n", time.Now().Format("15:04:05.000"), re.Type, re.Request.Method, re.Request.URL[:min(150, len(re.Request.URL))])
				if re.Request.PostData != "" {
					dec, err := url.QueryUnescape(re.Request.PostData)
					if err != nil {
						dec = re.Request.PostData
					}
					// Surface the signin-relevant keys first, cleanly.
					fields := map[string]string{}
					for _, kv := range strings.Split(dec, "&") {
						if i := strings.Index(kv, "="); i > 0 {
							fields[kv[:i]] = kv[i+1:]
						}
					}
					if len(fields) > 1 {
						keys := make([]string, 0, len(fields))
						for k := range fields {
							keys = append(keys, k)
						}
						sort.Strings(keys)
						for _, k := range keys {
							v := fields[k]
							if k == "Passwd" {
								fmt.Printf("    %-14s = <%d chars>", k, len(v))
							} else if len(v) > 900 {
								fmt.Printf("    %-14s = %q(len %d)", k, v[:900], len(v))
							} else {
								fmt.Printf("    %-14s = %q", k, v)
							}
							fmt.Println()
						}
					} else {
						fmt.Printf("    RAW: %s\n", dec[:min(600, len(dec))])
					}
				}
			case "Network.loadingFailed":
				key := "F:" + re.RequestID
				if seen[key] {
					continue
				}
				seen[key] = true
				if *match != "" && !strings.Contains(re.Request.URL, *match) {
					continue
				}
				fmt.Printf("[%s] XX FAILED %s\n", time.Now().Format("15:04:05.000"), re.RequestID)
		case "Network.responseReceived":
			key := "R:" + re.RequestID
			if seen[key] {
				continue
			}
			seen[key] = true
			ru := re.Response.URL
			if *match != "" && !strings.Contains(ru, *match) {
				continue
			}
			fmt.Printf("[%s] <-- %d %s (id %s, %s)\n", time.Now().Format("15:04:05.000"), re.Response.Status, ru[:min(120, len(ru))], re.RequestID, re.Response.MimeType)
			if !*capResp {
				continue
			}
			time.Sleep(250 * time.Millisecond)
			var rb respBody
			raw, err := sess.Call(ctx, "Network.getResponseBody", map[string]any{"requestId": re.RequestID})
			if err != nil {
				fmt.Printf("    body: <unavailable: %v>\n", err)
				continue
			}
			if err := json.Unmarshal(raw, &rb); err != nil {
				fmt.Printf("    body: <decode err: %v>\n", err)
				continue
			}
			if rb.Base64Enced {
				fmt.Printf("    body(base64,%d b): %s\n", len(rb.Body), rb.Body[:min(*respMax, len(rb.Body))])
			} else {
				fmt.Printf("    body(%d): %s\n", len(rb.Body), rb.Body[:min(*respMax, len(rb.Body))])
			}
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	fmt.Println("netcap: done")
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

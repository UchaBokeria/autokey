package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/uchabokeria/autokey/automation/internal/cdp"
)

func eval(client *cdp.Client, ctx context.Context, expr string) string {
	raw, err := client.Call(ctx, "Runtime.evaluate", map[string]any{
		"expression": expr, "returnByValue": true,
	}, "")
	if err != nil {
		return "ERR:" + err.Error()
	}
	var r struct {
		Result struct {
			Value any `json:"value"`
		} `json:"result"`
	}
	_ = json.Unmarshal(raw, &r)
	return fmt.Sprint(r.Result.Value)
}

func main() {
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	client, err := cdp.Dial(ctx, "ws://127.0.0.1:40185/devtools/page/8A35BDB336A239D51C4B1C01826AAB76")
	if err != nil {
		fmt.Fprintln(os.Stderr, "dial:", err)
		os.Exit(1)
	}
	defer func() { _ = client.Close() }()
	// Click the VISIBLE aria=Close div (index 5, 36x36) in-oopf.
	fmt.Println(eval(client, ctx, "(function(){var els=Array.from(document.querySelectorAll('div[aria-label=Close]'));for(var i=0;i<els.length;i++){var r=els[i].getBoundingClientRect();if(r.width>2&&r.height>2){els[i].click();return 'x-clicked'}}return 'NONE'})()"))
	time.Sleep(8 * time.Second)
	fmt.Println(eval(client, ctx, "(function(){var t=document.body.innerText||'';return t.slice(0,150)})()"))
}

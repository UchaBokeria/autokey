// Package captcha solves reCAPTCHA Enterprise widgets via the 2captcha
// human-worker API: submit sitekey+pageurl -> poll for token.
//
// Key from TWOCAPTCHA_KEY (never logged). Opt-in only: the Flow calls this
// solely when CaptchaStrategy == 2captcha-solve; pause-manual (default)
// never touches it.
package captcha

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Solve submits an Enterprise task and polls for the token. Returns the
// token plus the task id (for reportgood/reportbad accounting).
func Solve(ctx context.Context, key, sitekey, pageurl string) (token, taskID string, err error) {
	if key == "" {
		return "", "", fmt.Errorf("missing key (TWOCAPTCHA_KEY)")
	}
	id, err := submit(ctx, key, sitekey, pageurl)
	if err != nil {
		return "", "", err
	}
	tok, err := poll(ctx, key, id, 5*time.Minute)
	if err != nil {
		return "", id, err
	}
	return tok, id, nil
}

func submit(ctx context.Context, key, sitekey, pageurl string) (string, error) {
	q := url.Values{
		"key":        {key},
		"method":     {"userrecaptcha"},
		"enterprise": {"1"},
		"googlekey":  {sitekey},
		"pageurl":    {pageurl},
		"json":       {"1"},
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://2captcha.com/in.php?"+q.Encode(), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("submit: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	s := string(body)
	if !strings.Contains(s, `"status":1`) {
		return "", fmt.Errorf("submit rejected: %.120s", s)
	}
	i := strings.Index(s, `"request":"`)
	if i < 0 {
		return "", fmt.Errorf("bad submit reply: %.120s", s)
	}
	rest := s[i+len(`"request":"`):]
	if j := strings.Index(rest, `"`); j >= 0 {
		return rest[:j], nil
	}
	return "", fmt.Errorf("bad submit reply: %.120s", s)
}

func poll(ctx context.Context, key, id string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	wait := 5 * time.Second
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		default:
		}
		q := url.Values{"key": {key}, "action": {"get"}, "id": {id}, "json": {"1"}}
		req, _ := http.NewRequestWithContext(ctx, "GET", "https://2captcha.com/res.php?"+q.Encode(), nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", fmt.Errorf("poll: %w", err)
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		s := string(body)
		if strings.Contains(s, "CAPCHA_NOT_READY") {
			if time.Now().After(deadline) {
				return "", fmt.Errorf("timeout waiting for task %s", id)
			}
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(wait):
			}
			if wait < 15*time.Second {
				wait += 2 * time.Second
			}
			continue
		}
		if !strings.Contains(s, `"status":1`) {
			return "", fmt.Errorf("task failed: %.160s", s)
		}
		i := strings.Index(s, `"request":"`)
		if i < 0 {
			return "", fmt.Errorf("bad result reply: %.160s", s)
		}
		rest := s[i+len(`"request":"`):]
		if j := strings.Index(rest, `"`); j >= 0 {
			return rest[:j], nil
		}
		return "", fmt.Errorf("bad result reply: %.160s", s)
	}
}

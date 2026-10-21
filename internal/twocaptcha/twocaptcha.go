// Package twocaptcha solves reCAPTCHA Enterprise widgets via the 2captcha
// human-worker API and injects the token into the page.
//
// Flow: extract sitekey + pageurl from the live page -> in.php (task id) ->
// poll res.php (CAPCHA_NOT_READY backoff) -> token -> set
// g-recaptcha-response + dispatch Continue. For Meta's "Confirm you're
// human" gate the token goes to the reCAPTCHA Enterprise widget behind the
// Continue button; the gate's own submit then proceeds normally.
//
// Key lives in secrets.env as TWOCAPTCHA_KEY (0600, never logged, never in
// config). Strategy-gated: only runs when captcha_strategy=2captcha-solve.
package twocaptcha

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	inURL  = "https://2captcha.com/in.php"
	resURL = "https://2captcha.com/res.php"
)

// Solve submits a reCAPTCHA Enterprise task and polls for the token.
// sitekey and pageurl come from the live page; Key from TWOCAPTCHA_KEY.
func Solve(ctx context.Context, key, sitekey, pageurl string, pollTimeout time.Duration) (string, error) {
	if key == "" {
		return "", fmt.Errorf("twocaptcha: missing key (TWOCAPTCHA_KEY in secrets.env)")
	}
	if sitekey == "" || pageurl == "" {
		return "", fmt.Errorf("twocaptcha: need sitekey and pageurl")
	}
	id, err := submit(ctx, key, sitekey, pageurl)
	if err != nil {
		return "", err
	}
	return poll(ctx, key, id, pollTimeout)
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
	req, _ := http.NewRequestWithContext(ctx, "GET", inURL+"?"+q.Encode(), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("twocaptcha: submit: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	// {"status":1,"request":"2122988149"} or {"status":0,"request":"ERROR_..."}
	s := string(body)
	if !strings.Contains(s, `"status":1`) {
		return "", fmt.Errorf("twocaptcha: submit rejected: %.120s", s)
	}
	// Extract request id between quotes after "request".
	i := strings.Index(s, `"request":"`)
	if i < 0 {
		i = strings.Index(s, `"request":`)
		if i < 0 {
			return "", fmt.Errorf("twocaptcha: bad submit reply: %.120s", s)
		}
		rest := s[i+len(`"request":`):]
		rest = strings.Trim(rest, `"} `)
		if rest == "" {
			return "", fmt.Errorf("twocaptcha: bad submit reply: %.120s", s)
		}
		return rest, nil
	}
	rest := s[i+len(`"request":"`):]
	if j := strings.Index(rest, `"`); j >= 0 {
		return rest[:j], nil
	}
	return "", fmt.Errorf("twocaptcha: bad submit reply: %.120s", s)
}

func poll(ctx context.Context, key, id string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	if timeout <= 0 {
		deadline = time.Now().Add(5 * time.Minute)
	}
	wait := 5 * time.Second
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		default:
		}
		q := url.Values{"key": {key}, "action": {"get"}, "id": {id}, "json": {"1"}}
		req, _ := http.NewRequestWithContext(ctx, "GET", resURL+"?"+q.Encode(), nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", fmt.Errorf("twocaptcha: poll: %w", err)
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		s := string(body)
		if strings.Contains(s, "CAPCHA_NOT_READY") {
			if time.Now().After(deadline) {
				return "", fmt.Errorf("twocaptcha: timeout waiting for task %s", id)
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
			return "", fmt.Errorf("twocaptcha: task failed: %.160s", s)
		}
		i := strings.Index(s, `"request":"`)
		if i < 0 {
			return "", fmt.Errorf("twocaptcha: bad result reply: %.160s", s)
		}
		rest := s[i+len(`"request":"`):]
		if j := strings.Index(rest, `"`); j >= 0 {
			return rest[:j], nil
		}
		return "", fmt.Errorf("twocaptcha: bad result reply: %.160s", s)
	}
}

// ReportGood tells 2captcha the token was accepted (priority routing).
func ReportGood(ctx context.Context, key, id string) {
	q := url.Values{"key": {key}, "action": {"reportgood"}, "id": {id}}
	req, _ := http.NewRequestWithContext(ctx, "GET", resURL+"?"+q.Encode(), nil)
	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		resp.Body.Close()
	}
}

// ReportBad tells 2captcha the token was rejected (refund path).
func ReportBad(ctx context.Context, key, id string) {
	q := url.Values{"key": {key}, "action": {"reportbad"}, "id": {id}}
	req, _ := http.NewRequestWithContext(ctx, "GET", resURL+"?"+q.Encode(), nil)
	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		resp.Body.Close()
	}
}

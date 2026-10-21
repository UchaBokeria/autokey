// Package capsolver solves reCAPTCHA Enterprise widgets via the CapSolver
// AI API: createTask (ReCaptchaV2EnterpriseTask) -> poll for the token.
//
// Key from CAPSOLVER_KEY (never logged). Opt-in only: the Flow calls this
// solely when CaptchaStrategy == capsolver-solve; pause-manual (default)
// never touches it. 2captcha-solve stays as a separate opt-in.
package capsolver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const endpoint = "https://api.capsolver.com"

// Solve submits an Enterprise task and polls for the token. enterpriseData
// carries the optional `s` blob (Meta's __cci equivalent); empty string
// omits it. Returns the token plus the task id.
func Solve(ctx context.Context, key, sitekey, pageurl, enterpriseData string) (token, taskID string, err error) {
	return SolveEnterprise(ctx, key, sitekey, pageurl, "", enterpriseData)
}

// SolveEnterprise submits an Enterprise task with the page's own score
// inputs: action (grecaptcha.enterprise.execute action, e.g. "login" /
// "checkpoint") plus the optional `s` payload blob. Empty action solves
// without pageAction (generic). Mirrors the worker's own ut() shape:
// ReCaptchaV2TaskProxyLess + enterprisePayload {s} + pageAction +
// metadata {pageURL, title}. Returns the token plus the task id.
func SolveEnterprise(ctx context.Context, key, sitekey, pageurl, action, enterpriseData string) (token, taskID string, err error) {
	if key == "" {
		return "", "", fmt.Errorf("missing key (CAPSOLVER_KEY)")
	}
	id, err := submitEnterprise(ctx, key, sitekey, pageurl, action, enterpriseData)
	if err != nil {
		return "", "", err
	}
	tok, err := poll(ctx, key, id, 5*time.Minute)
	if err != nil {
		return "", id, err
	}
	return tok, id, nil
}

// Balance returns the current USD balance (for preflight checks).
func Balance(ctx context.Context, key string) (float64, error) {
	body, _ := json.Marshal(map[string]string{"clientKey": key})
	resp, err := post(ctx, "/getBalance", body)
	if err != nil {
		return 0, err
	}
	var r struct {
		ErrorID int     `json:"errorId"`
		Balance float64 `json:"balance"`
		ErrorDescription string `json:"errorDescription"`
	}
	if err := json.Unmarshal(resp, &r); err != nil {
		return 0, fmt.Errorf("balance parse: %w", err)
	}
	if r.ErrorID != 0 {
		return 0, fmt.Errorf("balance: %s", r.ErrorDescription)
	}
	return r.Balance, nil
}

func submit(ctx context.Context, key, sitekey, pageurl, enterpriseData string) (string, error) {
	return submitEnterprise(ctx, key, sitekey, pageurl, "", enterpriseData)
}

func submitEnterprise(ctx context.Context, key, sitekey, pageurl, action, enterpriseData string) (string, error) {
	// ProxyLess: the solver works its own egress. The proxied task type
	// demands our proxy creds (rejected: "Missing proxy params") — never
	// hand the residential proxy to a third party.
	task := map[string]any{
		"type":       "ReCaptchaV2EnterpriseTaskProxyLess",
		"websiteURL": pageurl,
		"websiteKey": sitekey,
	}
	// Page's own score inputs (worker ut() shape): without pageAction +
	// enterprisePayload + metadata the token solves a generic action and
	// Meta's backend score check rejects it (gate stays after a valid
	// token submit). Metadata binds page URL/title.
	title := pageurl
	if i := strings.Index(pageurl, "?"); i >= 0 {
		title = pageurl[:i]
	}
	task["metadata"] = map[string]string{"pageURL": pageurl, "title": title}
	if action != "" {
		task["pageAction"] = action
	}
	if enterpriseData != "" {
		task["enterprisePayload"] = map[string]string{"s": enterpriseData}
	}
	body, _ := json.Marshal(map[string]any{"clientKey": key, "task": task})
	resp, err := post(ctx, "/createTask", body)
	if err != nil {
		return "", err
	}
	var r struct {
		ErrorID int    `json:"errorId"`
		TaskID  string `json:"taskId"`
		ErrorDescription string `json:"errorDescription"`
	}
	if err := json.Unmarshal(resp, &r); err != nil {
		return "", fmt.Errorf("submit parse: %w", err)
	}
	if r.ErrorID != 0 || r.TaskID == "" {
		return "", fmt.Errorf("submit rejected: %s", r.ErrorDescription)
	}
	return r.TaskID, nil
}

func poll(ctx context.Context, key, id string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		default:
		}
		body, _ := json.Marshal(map[string]string{"clientKey": key, "taskId": id})
		resp, err := post(ctx, "/getTaskResult", body)
		if err != nil {
			return "", err
		}
		var r struct {
			ErrorID int    `json:"errorId"`
			Status  string `json:"status"`
			Solution struct {
				GRecaptchaResponse string `json:"gRecaptchaResponse"`
			} `json:"solution"`
			ErrorDescription string `json:"errorDescription"`
		}
		if err := json.Unmarshal(resp, &r); err != nil {
			return "", fmt.Errorf("poll parse: %w", err)
		}
		if r.ErrorID != 0 {
			return "", fmt.Errorf("task failed: %s", r.ErrorDescription)
		}
		switch r.Status {
		case "ready":
			if r.Solution.GRecaptchaResponse == "" {
				return "", fmt.Errorf("task ready with empty token")
			}
			return r.Solution.GRecaptchaResponse, nil
		case "failed":
			return "", fmt.Errorf("task failed: %s", r.ErrorDescription)
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("timeout waiting for task %s", id)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

func post(ctx context.Context, path string, body []byte) ([]byte, error) {
	req, _ := http.NewRequestWithContext(ctx, "POST", endpoint+path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("post %s: %w", path, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("post %s: http %d: %.120s", path, resp.StatusCode, out)
	}
	return out, nil
}

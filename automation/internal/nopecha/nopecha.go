// Package nopecha solves reCAPTCHA image challenges (select-grid) via the
// NopeCHA AI Recognition API: submit cropped grid pixels -> poll -> bool
// array of cells to click.
//
// Key from NOPECHA_KEY (never logged). Opt-in only: the Flow calls this
// solely when CaptchaStrategy == nopecha-solve; pause-manual (default)
// never touches it. Complements (not replaces) the token solvers:
// tokens first (CapSolver/2captcha), image grid second.
package nopecha

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

const endpoint = "https://api.nopecha.com/"

// SolveGrid submits grid pixels (PNG bytes) with the challenge prompt
// (e.g. "Select all images with a bus.") and grid size ("3x3"/"4x4").
// Returns the row-major click mask (true = click this cell).
func SolveGrid(ctx context.Context, key, task string, grid string, png []byte) ([]bool, error) {
	if key == "" {
		return nil, fmt.Errorf("missing key (NOPECHA_KEY)")
	}
	id, err := submit(ctx, key, task, grid, png)
	if err != nil {
		return nil, err
	}
	return poll(ctx, key, id, 90*time.Second)
}

func submit(ctx context.Context, key, task, grid string, png []byte) (string, error) {
	body, _ := json.Marshal(map[string]any{
		"type":       "recaptcha",
		"task":       task,
		"grid":       grid,
		"image_data": []string{base64.StdEncoding.EncodeToString(png)},
		"key":        key,
	})
	req, _ := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("submit: %w", err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	var r struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(out, &r); err != nil || r.Data == "" {
		return "", fmt.Errorf("submit rejected: %.160s", out)
	}
	return r.Data, nil
}

func poll(ctx context.Context, key, id string, timeout time.Duration) ([]bool, error) {
	deadline := time.Now().Add(timeout)
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		u := fmt.Sprintf("%s?key=%s&id=%s", endpoint, key, id)
		req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("poll: %w", err)
		}
		out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		var r struct {
			Data []bool `json:"data"`
		}
		if err := json.Unmarshal(out, &r); err != nil || r.Data == nil {
			// Not ready yet (job id echoed back) — keep polling.
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("timeout waiting for job %s: %.120s", id, out)
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(4 * time.Second):
			}
			continue
		}
		return r.Data, nil
	}
}

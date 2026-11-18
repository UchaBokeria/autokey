package nopecha

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// SolveText runs NopeCHA's textcaptcha (image OCR) job — the solver
// Google's own distorted-word login captchas ("Type the text you hear
// or see"). Returns the recognized text.
func SolveText(ctx context.Context, key string, png []byte) (string, error) {
	if key == "" {
		return "", fmt.Errorf("missing key (NOPECHA_KEY)")
	}
	body, _ := json.Marshal(map[string]any{
		"type":       "textcaptcha",
		"image_data": []string{base64.StdEncoding.EncodeToString(png)},
		"key":        key,
	})
	req, _ := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("submit: %w", err)
	}
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	var first struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(out, &first); err != nil {
		return "", fmt.Errorf("submit decode: %w", err)
	}
	// textcaptcha submits echo a job id — poll for the actual text.
	if first.Data != "" {
		return pollText(ctx, key, first.Data, 90*time.Second)
	}
	return "", fmt.Errorf("empty submit response: %.120s", out)
}

func pollText(ctx context.Context, key, id string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for {
		u := fmt.Sprintf("%s?key=%s&id=%s", endpoint, key, id)
		req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", fmt.Errorf("poll: %w", err)
		}
		out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		// Poll responses are {"data":["text"]}; while pending the server
		// echoes the 64-hex job id — skip those.
		var r struct {
			Data []string `json:"data"`
		}
		if err := json.Unmarshal(out, &r); err == nil && len(r.Data) > 0 && r.Data[0] != "" && !(len(r.Data[0]) == 64 && looksLikeJobID(r.Data[0])) {
			return strings.TrimSpace(r.Data[0]), nil
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("timeout waiting for job %s: %.120s", id, out)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(4 * time.Second):
		}
	}
}

// looksLikeJobID: NopeCHA echoes hex job ids while processing.
func looksLikeJobID(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

package modal

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// solveImageCaptcha runs CapSolver's ImageToTextTask on a base64 image
// and returns the answer text. Google's "type the text you see"
// challenges are single distorted words — ImageToText handles them.
func solveImageCaptcha(ctx context.Context, clientKey, b64 string) (string, error) {
	if clientKey == "" {
		return "", fmt.Errorf("no capsolver key")
	}
	type taskReq struct {
		ClientKey string `json:"clientKey"`
		Task      struct {
			Type string `json:"type"`
			Body string `json:"body"`
		} `json:"task"`
	}
	tr := taskReq{ClientKey: clientKey}
	tr.Task.Type = "ImageToTextTask"
	tr.Task.Body = b64
	raw, _ := json.Marshal(tr)
	hctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(hctx, "POST", "https://api.capsolver.com/createTask", bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		ErrorID          int    `json:"errorId"`
		Status           string `json:"status"`
		Solution         struct {
			Text string `json:"text"`
		} `json:"solution"`
		ErrorDescription string `json:"errorDescription"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	if out.ErrorID != 0 || out.Solution.Text == "" {
		return "", fmt.Errorf("capsolver: %s", strings.TrimSpace(out.ErrorDescription+", status "+out.Status))
	}
	return out.Solution.Text, nil
}

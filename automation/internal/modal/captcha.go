package modal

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
		TaskID           string `json:"taskId"`
		Solution         struct {
			Text string `json:"text"`
		} `json:"solution"`
		ErrorDescription string `json:"errorDescription"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	if out.ErrorID != 0 {
		return "", fmt.Errorf("capsolver: %s", strings.TrimSpace(out.ErrorDescription+", status "+out.Status))
	}
	if out.Solution.Text != "" {
		// VERIFIED Nov-23: CapSolver usually answers ~3-5s SYNCHRONOUSLY
		// in the createTask response itself ("rdmn", "wzud", "mwuh").
		return out.Solution.Text, nil
	}
	// Queued: poll getTaskResult until ready (answer was observed to also
	// land here after a duplicate createTask — dedup by image).
	if out.TaskID == "" {
		return "", fmt.Errorf("capsolver: no solution, no taskId (status %s)", out.Status)
	}
	deadline := time.Now().Add(50 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(3 * time.Second)
		poll, err := http.NewRequestWithContext(hctx, "POST", "https://api.capsolver.com/getTaskResult",
			bytes.NewReader([]byte(`{"clientKey":"`+clientKey+`","taskId":"`+out.TaskID+`"}`)))
		if err != nil {
			return "", err
		}
		poll.Header.Set("Content-Type", "application/json")
		presp, err := http.DefaultClient.Do(poll)
		if err != nil {
			return "", err
		}
		var pout struct {
			ErrorID   int    `json:"errorId"`
			Status    string `json:"status"`
			Solution  struct {
				Text string `json:"text"`
			} `json:"solution"`
			ErrorDesc string `json:"errorDescription"`
		}
		err = json.NewDecoder(io.LimitReader(presp.Body, 1<<20)).Decode(&pout)
		presp.Body.Close()
		if err != nil {
			return "", err
		}
		if pout.ErrorID != 0 {
			return "", fmt.Errorf("capsolver poll: %s", pout.ErrorDesc)
		}
		if pout.Solution.Text != "" {
			return pout.Solution.Text, nil
		}
	}
	return "", fmt.Errorf("capsolver: timed out waiting for %s", out.TaskID)
}

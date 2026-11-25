// Package smspool is a minimal smspool.net client for automated SMS
// verification: purchase a Google-capable number, poll /sms/check until
// the code arrives. No-SMS orders refund to balance automatically.
package smspool

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const base = "https://api.smspool.net"

type Client struct {
	Key  string
	HTTP *http.Client
}

func New(key string) *Client {
	return &Client{Key: key, HTTP: &http.Client{Timeout: 30 * time.Second}}
}

// post issues a form-encoded POST (SMSPool's native style) and decodes
// the JSON response into dst.
func (c *Client) post(ctx context.Context, path string, form url.Values, dst any) error {
	req, err := http.NewRequestWithContext(ctx, "POST", base+path, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("smspool %s: %s", path, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(dst)
}

type Purchase struct {
	Success        int     `json:"success"`
	Number         int64   `json:"number"`       // full number with country code, no +
	CC             string  `json:"cc"`          // country code digits
	PhoneNumber    string  `json:"phonenumber"` // local part
	OrderID        string  `json:"orderid"`
	Country        string  `json:"country"`
	Service        string  `json:"service"`
	Cost           json.Number `json:"cost"`
	CurrentBalance json.Number `json:"current_balance"`
	ExpiresIn      int     `json:"expires_in"`
	Message        string  `json:"message"`
}

// Purchase orders a number: country "1" = United States, service "395"
// = Google/Gmail. Auto-refunded if no SMS arrives.
func (c *Client) Purchase(ctx context.Context, country, service string) (*Purchase, error) {
	form := url.Values{"key": {c.Key}, "country": {country}, "service": {service}}
	var p Purchase
	if err := c.post(ctx, "/purchase/sms", form, &p); err != nil {
		return nil, err
	}
	if p.Success != 1 {
		return nil, fmt.Errorf("purchase failed: %s", p.Message)
	}
	return &p, nil
}

type Check struct {
	Status    int    `json:"status"`
	SMS       string `json:"sms"`
	FullSMS   string `json:"full_sms"`
	ExpiresIn int    `json:"expires_in"`
}

// Check polls one order. Status 1 = pending; an SMS field means the
// code arrived (SMSPool extracts it).
func (c *Client) Check(ctx context.Context, orderID string) (*Check, error) {
	form := url.Values{"key": {c.Key}, "orderid": {orderID}}
	var ck Check
	if err := c.post(ctx, "/sms/check", form, &ck); err != nil {
		return nil, err
	}
	return &ck, nil
}

// Cancel refunds a not-yet-delivered order (allowed ~60s after purchase).
func (c *Client) Cancel(ctx context.Context, orderID string) error {
	form := url.Values{"key": {c.Key}, "orderid": {orderID}}
	var out map[string]any
	return c.post(ctx, "/sms/cancel", form, &out)
}

// WaitForCode polls until the code lands or timeout.
func (c *Client) WaitForCode(ctx context.Context, orderID string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ck, err := c.Check(ctx, orderID)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(ck.SMS) != "" {
			return strings.TrimSpace(ck.SMS), nil
		}
		if strings.TrimSpace(ck.FullSMS) != "" {
			return strings.TrimSpace(ck.FullSMS), nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	return "", fmt.Errorf("no sms within %s", timeout)
}

// Package fivesim is a minimal 5sim.net client for automated SMS
// verification: buy a virtual number for Google, poll until the SMS
// code lands, finish the order. Auto-refund on no-delivery.
package fivesim

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const base = "https://api.5sim.net/v1"

type Client struct {
	Key string
	HTTP *http.Client
}

func New(key string) *Client {
	return &Client{Key: key, HTTP: &http.Client{Timeout: 30 * time.Second}}
}

func (c *Client) get(ctx context.Context, path string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", base+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("5sim %s: %s", path, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(dst)
}

type Order struct {
	ID      int    `json:"id"`
	Phone   string `json:"phone"`
	Operator string `json:"operator"`
	Product string `json:"product"`
	Price   float64 `json:"price"`
	Status  string `json:"status"`
	SMS     []SMS  `json:"sms"`
	Country string `json:"country"`
}

type SMS struct {
	CreatedAt string `json:"created_at"`
	Sender    string `json:"sender"`
	Text      string `json:"text"`
	Code      string `json:"code"`
}

// BuyActivation purchases a number for product (e.g. "google") in the
// given 5sim country (e.g. "england", "georgia", "any"). Returns the order.
func (c *Client) BuyActivation(ctx context.Context, country, operator, product string) (*Order, error) {
	var o Order
	if err := c.get(ctx, "/user/buy/activation/"+country+"/"+operator+"/"+product, &o); err != nil {
		return nil, err
	}
	return &o, nil
}

// Check polls the order's current state (sms list fills when delivered).
func (c *Client) Check(ctx context.Context, id int) (*Order, error) {
	var o Order
	if err := c.get(ctx, "/user/check/"+fmt.Sprint(id), &o); err != nil {
		return nil, err
	}
	return &o, nil
}

func (c *Client) Finish(ctx context.Context, id int) error {
	var o Order
	return c.get(ctx, "/user/finish/"+fmt.Sprint(id), &o)
}

func (c *Client) Cancel(ctx context.Context, id int) error {
	var o Order
	return c.get(ctx, "/user/cancel/"+fmt.Sprint(id), &o)
}

type priceRow struct {
	Cost  float64 `json:"cost"`
	Count int     `json:"count"`
	Rate  float64 `json:"rate"`
}

// BestCountry queries current google prices across countries and picks
// the cheapest with stock and a delivery rate >= 80%.
func (c *Client) BestCountry(ctx context.Context, product string) (country, operator string, cost float64, err error) {
	req, err := http.NewRequestWithContext(ctx, "GET", base+"/guest/prices?product="+url.QueryEscape(product), nil)
	if err != nil {
		return "", "", 0, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", "", 0, fmt.Errorf("prices: %s", resp.Status)
	}
	var prices map[string]map[string]map[string]priceRow
	if err := json.NewDecoder(resp.Body).Decode(&prices); err != nil {
		return "", "", 0, err
	}
	best := 1e9
	for ctry, prods := range prices {
		for op, row := range prods[product] {
			if row.Count <= 0 || row.Rate < 80 {
				continue
			}
			if row.Cost < best {
				best = row.Cost
				country, operator, cost = ctry, op, row.Cost
			}
		}
	}
	if country == "" {
		return "", "", 0, fmt.Errorf("no stock for %s", product)
	}
	return country, operator, cost, nil
}

// WaitForCode polls Check until an SMS code arrives or timeout. Returns
// the code and the order id.
func (c *Client) WaitForCode(ctx context.Context, id int, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		o, err := c.Check(ctx, id)
		if err != nil {
			return "", err
		}
		for _, s := range o.SMS {
			code := strings.TrimSpace(s.Code)
			if code == "" {
				// Fall back to parsing digits out of the text.
				code = firstDigitRun(s.Text)
			}
			if code != "" {
				return code, nil
			}
		}
		if o.Status == "CANCELED" || o.Status == "BANNED" || o.Status == "TIMEOUT" {
			return "", fmt.Errorf("order %d: %s (no sms)", id, o.Status)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	return "", fmt.Errorf("no sms within %s", timeout)
}

func firstDigitRun(s string) string {
	var out []rune
	started := false
	for _, r := range s {
		if r >= '0' && r <= '9' {
			out = append(out, r)
			started = true
		} else if started {
			break
		}
	}
	return string(out)
}

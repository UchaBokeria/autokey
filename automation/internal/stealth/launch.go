// Package stealth launches a real Chrome channel browser with a fresh
// profile and stealth-leaning defaults: headless=new (no headless tells),
// no --enable-automation switch, real UA/locale/timezone, and human
// timing left to the caller. Target-aware cert handling: the local mock
// uses a self-signed cert, so --ignore-certificate-errors is on unless
// StrictTLS is set.
package stealth

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"time"
)

// Options tunes the launch. Zero values pick sane defaults.
type Options struct {
	// ChromePath overrides binary discovery. Env CHROME_PATH wins.
	ChromePath string
	// Headless uses headless=new. Set false for a visible window.
	Headless bool
	// Headed forces a visible window even though Headless defaults true.
	// Prefer Headed over Headless:false for readability at call sites.
	Headed bool
	// ProfileDir reuses a profile; default is a fresh temp dir per run.
	ProfileDir string
	// RemotePort fixes the DevTools port; default picks a free one.
	RemotePort int
	// Width/Height viewport. Default 1366x768.
	Width, Height int
	// Locale, e.g. en-US. Timezone IANA name, e.g. America/New_York.
	Locale, Timezone string
	// StrictTLS disables --ignore-certificate-errors.
	StrictTLS bool
	// ExtraArgs appended verbatim.
	ExtraArgs []string
}

// Browser is a running Chrome with its DevTools port.
type Browser struct {
	Cmd      *exec.Cmd
	Port     int
	Profile  string
	tempProf bool
}

// ChromeCandidates in preference order.
func ChromeCandidates() []string {
	if p := os.Getenv("CHROME_PATH"); p != "" {
		return []string{p}
	}
	return []string{
		"/opt/google/chrome/chrome",
		"/usr/bin/google-chrome",
		"/usr/bin/google-chrome-stable",
		"/usr/bin/chromium",
		"/usr/bin/chromium-browser",
		"/snap/bin/chromium",
	}
}

// FindChrome returns the first existing binary.
func FindChrome() (string, error) {
	for _, p := range ChromeCandidates() {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	return "", fmt.Errorf("no Chrome binary found (tried %v); set CHROME_PATH", ChromeCandidates())
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// Launch starts Chrome and waits for DevTools to answer.
func Launch(ctx context.Context, o Options) (*Browser, error) {
	bin, err := FindChrome()
	if o.ChromePath != "" {
		bin = o.ChromePath
	}
	if err != nil && o.ChromePath == "" {
		return nil, err
	}
	if o.Width == 0 {
		o.Width = 1366
	}
	if o.Height == 0 {
		o.Height = 768
	}
	if o.Locale == "" {
		o.Locale = "en-US"
	}
	profile := o.ProfileDir
	temp := false
	if profile == "" {
		profile, err = os.MkdirTemp("", "stealth-prof-")
		if err != nil {
			return nil, err
		}
		temp = true
	}
	port := o.RemotePort
	if port == 0 {
		port, err = freePort()
		if err != nil {
			return nil, err
		}
	}
	headless := !o.Headed || o.Headless
	args := []string{
		"--no-first-run",
		"--no-default-browser-check",
		fmt.Sprintf("--user-data-dir=%s", profile),
		fmt.Sprintf("--remote-debugging-port=%d", port),
		fmt.Sprintf("--window-size=%d,%d", o.Width, o.Height),
		fmt.Sprintf("--lang=%s", o.Locale),
		fmt.Sprintf("--accept-lang=%s,%s;q=0.9", o.Locale, o.Locale[:2]),
		"--disable-background-networking",
		"--disable-sync",
		"--noerrdialogs",
	}
	if headless {
		args = append(args, "--headless=new")
	}
	if o.Timezone != "" {
		args = append(args, "--timezone="+o.Timezone)
	}
	if !o.StrictTLS {
		args = append(args, "--ignore-certificate-errors")
	}
	if os.Geteuid() == 0 {
		args = append(args, "--no-sandbox")
	}
	// NOTE: deliberately no --enable-automation and no
	// --disable-blink-features flag games; headless=new on the real
	// channel already drops navigator.webdriver + headless tells.
	args = append(args, o.ExtraArgs...)

	cmd := exec.Command(bin, args...)
	cmd.Stdout = nil
	var serr []byte
	_ = serr
	if err := cmd.Start(); err != nil {
		if temp {
			os.RemoveAll(profile)
		}
		return nil, fmt.Errorf("start chrome: %w", err)
	}
	b := &Browser{Cmd: cmd, Port: port, Profile: profile, tempProf: temp}
	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			b.Close()
			return nil, ctx.Err()
		}
		req, _ := http.NewRequestWithContext(ctx, "GET",
			fmt.Sprintf("http://127.0.0.1:%d/json/version", port), nil)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			var v struct {
				Browser string `json:"Browser"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&v)
			resp.Body.Close()
			if v.Browser != "" {
				return b, nil
			}
		}
		select {
		case <-ctx.Done():
			b.Close()
			return nil, ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	b.Close()
	return nil, fmt.Errorf("chrome DevTools did not come up on :%d", port)
}

// Close kills Chrome and removes a temp profile.
func (b *Browser) Close() error {
	if b.Cmd != nil && b.Cmd.Process != nil {
		_ = b.Cmd.Process.Kill()
		_, _ = b.Cmd.Process.Wait()
	}
	if b.tempProf {
		os.RemoveAll(b.Profile)
	}
	return nil
}

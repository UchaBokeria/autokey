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
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/uchabokeria/autokey/automation/internal/socksfwd"
)

// Options tunes the launch. Zero values pick sane defaults.
type Options struct {
	// ChromePath overrides binary discovery. Env CHROME_PATH wins.
	ChromePath string
	// Display sets DISPLAY for the child (Xvfb-headed background runs,
	// fallback B). Empty = inherit. Wayland is always stripped for the
	// child (Ozone prefers it and never maps on X).
	Display string
	// Headless uses headless=new. Set false for a visible window.
	Headless bool
	// Headed forces a visible window even though Headless defaults true.
	// Prefer Headed over Headless:false for readability at call sites.
	Headed bool
	// ProfileDir reuses a profile; default is a fresh temp dir per run.
	ProfileDir string
	// ProfileCopy treats ProfileDir as a read-only master: each launch
	// copies it to a temp dir (trust without live sessions). The copy is
	// removed on Close. Use for real-profile runs.
	ProfileCopy bool
	// SeedExtensionKeys writes solver API keys into the RUN COPY's
	// extension storage before launch (map extension-id -> key). The
	// policy-installed CapSolver reads its key from chrome.storage.local
	// key "defaultConfig" (full-shape JSON, apiKey first); seeding the
	// copy (not the master) keeps secrets out of frozen profiles.
	// Implemented: appends a LevelDB SET record to the extension's
	// 000003.log (shape captured from a CfT-written log). Verified:
	// Chrome compacts it in and the key is live (worker spends balance).
	SeedExtensionKeys map[string]string
	// RemotePort fixes the DevTools port; default picks a free one.
	RemotePort int
	// Width/Height viewport. Default 1366x768.
	Width, Height int
	// Locale, e.g. en-US. Timezone IANA name, e.g. America/New_York.
	Locale, Timezone string
	// StrictTLS disables --ignore-certificate-errors.
	StrictTLS bool
	// ProxyServer is the --proxy-server value WITHOUT credentials
	// (socks5://host:port, http://host:port). Chrome can't parse inline
	// user:pass@ — auth arrives via CDP Fetch.authChallengeResponse
	// (see Client.SetProxyAuth). Empty = direct.
	ProxyServer string
	// ProxyPAC is a PAC URL (file:// or http(s)://). PAC DOES accept
	// inline SOCKS5 creds (SOCKS5 user:pass@host:port) — fallback when
	// flag+CDP-auth stalls. Empty = unused.
	ProxyPAC string
	// ProxyUser/ProxyPass authenticate the upstream proxy. Chrome's SOCKS5
	// greeting offers no-auth ONLY (verified on the wire), so creds can't
	// ride the flag: when set, Launch starts a loopback socksfwd forwarder
	// (no-auth locally, user/pass upstream) and points Chrome at it.
	// Stopped on Browser.Close. Empty user = direct flag, no forwarder.
	ProxyUser string
	ProxyPass string
	// NoExtensions disables all extensions. Real-profile copies carry
	// dozens (22 seen) whose background pages stall first navigation;
	// trust comes from cookies/history, not active extensions.
	NoExtensions bool
	// ExtensionDir loads ONE unpacked extension (e.g. CapSolver's) via
	// --load-extension. Takes precedence over NoExtensions for this one
	// dir: Chrome runs with extensions enabled but only this one loaded
	// (--disable-extensions-except). Empty = no extension loaded.
	ExtensionDir string
	// ExtraArgs appended verbatim.
	ExtraArgs []string
}

// Browser is a running Chrome with its DevTools port.
type Browser struct {
	Cmd      *exec.Cmd
	Port     int
	Profile  string
	tempProf bool
	// fwd is the loopback proxy forwarder (nil when no proxy auth).
	// Concrete pointer type: a typed-nil in an interface field would
	// make Close() panic on a nil receiver (caught by mock regression).
	fwd *socksfwd.Forwarder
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

// isUnbranded reports whether the browser binary honors --load-extension
// (CfT/Chromium). Branded google-chrome ignores it; the binary path is
// the reliable signal (verified: "not allowed in Google Chrome").
func isUnbranded(bin string) bool {
	b := bin
	for _, s := range []string{"chromium", "chrome-headless-shell", "chrome-linux", "cft"} {
		if len(b) >= len(s) && containsFold(b, s) {
			return true
		}
	}
	return false
}

func containsFold(hay, needle string) bool {
	if len(needle) > len(hay) {
		return false
	}
	for i := 0; i+len(needle) <= len(hay); i++ {
		match := true
		for j := 0; j < len(needle); j++ {
			a, c := hay[i+j], needle[j]
			if a >= 'A' && a <= 'Z' {
				a += 32
			}
			if c >= 'A' && c <= 'Z' {
				c += 32
			}
			if a != c {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// copyFile copies one file, closing both handles before returning.
func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

// copyDir recursively copies src to dst (profile master -> per-run copy).
// Symlinks are skipped (Singleton sockets); permissions preserved.
func copyDir(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			// MkdirAll only applies mode to CREATED dirs; umask can
			// still strip bits on some systems. Chmod explicitly so
			// the copy keeps source permissions (700 dirs stay 700 —
			// Chrome refuses to read otherwise-shaped profile dirs).
			if err := os.MkdirAll(target, info.Mode()); err != nil {
				return err
			}
			return os.Chmod(target, info.Mode())
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		// Copy one file, closing handles immediately (defer in a
		// Walk loop leaks FDs until the whole tree is done — with
		// thousands of files the process hits EMFILE and silently
		// skips the tail, e.g. Default/Extensions. Verified: 0-file
		// Extensions dir + empty prefs entry after copy.
		if err := copyFile(path, target, info.Mode()); err != nil {
			return nil // best-effort: locked DBs etc. — Chrome repairs
		}
		return nil
	})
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
	} else if o.ProfileCopy {
		// Per-run copy of a master profile: trust signals (cookies,
		// history, extensions state, fingerprint residue) WITHOUT live
		// SSO sessions. A reused dir resumes previous runs' logins and
		// hijacks new flows into stale accounts (verified: fresh email
		// walked into the previous run's code screen). Copy, drop locks,
		// then clear session cookies for the target origin below.
		cp, err := os.MkdirTemp("", "stealth-profcp-")
		if err != nil {
			return nil, err
		}
		if err := copyDir(profile, cp); err != nil {
			os.RemoveAll(cp)
			return nil, fmt.Errorf("profile copy: %w", err)
		}
		// Verify the copy actually landed (copyDir is best-effort and
		// silently skips locked files; a half-copy boots a WRONG profile
		// with no extensions and no trust — fail loud instead). Count
		// extension DIRS (not files: Chrome prunes files post-launch, so
		// count at copy time, right here).
		if _, err := os.Stat(filepath.Join(cp, "Default", "Preferences")); err != nil {
			os.RemoveAll(cp)
			return nil, fmt.Errorf("profile copy incomplete (no Default/Preferences): %w", err)
		}
		if srcExt, err := os.ReadDir(filepath.Join(profile, "Default", "Extensions")); err == nil {
			dstExt, _ := os.ReadDir(filepath.Join(cp, "Default", "Extensions"))
			if len(dstExt) < len(srcExt) {
				os.RemoveAll(cp)
				return nil, fmt.Errorf("profile copy incomplete (extensions %d/%d)", len(dstExt), len(srcExt))
			}
		}
		profile = cp
		temp = true // owned: removed on Close
		for _, n := range []string{"SingletonLock", "SingletonSocket", "SingletonCookie"} {
			_ = os.Remove(profile + string(os.PathSeparator) + n)
		}
		// Secure Preferences carries a device-bound MAC over extension
		// state — but ONLY when it contains one (real profiles). Our
		// lean masters carry a 95-byte stub ({"protection":{...}}, no
		// "extensions" key): deleting a stub is harmless, and Chrome
		// rebuilds it. The Extensions wipe observed earlier came from
		// BRANDED Chrome MAC enforcement; CfT/unbranded builds do not
		// enforce it (copied extensions simply run). Keep the delete:
		// stale MACs are worse than missing ones.
		_ = os.Remove(filepath.Join(profile, "Default", "Secure Preferences"))
		_ = os.Remove(filepath.Join(profile, "Default", "Secure Preferences-journal"))
		// Drop live session cookies (top-level + Default subdir): the copy
		// must not resume previous runs' SSO logins (verified hijack:
		// fresh email walked into the prior run's code screen via live
		// auth.meta.com cookies). History, bookmarks, extensions state,
		// HSTS, and fingerprint residue stay — that's the trust.
		// User rule 2026-10-20: delete the DOMAIN cookie stores too
		// (not just the SQLite files) — stale auth.meta.com / dev.meta.ai
		// session cookies otherwise leak across runs and the fresh
		// account lands in the previous run's checkpoint/code screen.
		for _, n := range []string{"Cookies", "Cookies-journal"} {
			_ = os.Remove(filepath.Join(profile, n))
			_ = os.Remove(filepath.Join(profile, "Default", n))
		}
		for _, n := range []string{"Network", "Storage"} {
			_ = os.RemoveAll(filepath.Join(profile, "Default", n))
		}
		// Seed solver API keys into the RUN COPY's extension LevelDB
		// (offline record append — the worker reads defaultConfig at
		// startup; no live debugger attach needed, and workers reject
		// foreign attach with "Not allowed" anyway). Runs on
		// profile-copy masters (CapSolver files-on-disk, location 7).
		// ALWAYS runs when SeedExtensionKeys is set — even with
		// ExtensionDir (unpacked --load-extension shares the same
		// extension id/storage; the live seed is best-effort and the
		// offline record is the guarantee). The old skip left runs
		// keyless whenever the live seed warned and continued.
		if len(o.SeedExtensionKeys) > 0 {
			if err := seedExtensionKeys(cp, o.SeedExtensionKeys); err != nil {
				os.RemoveAll(cp)
				return nil, fmt.Errorf("seed extension keys: %w", err)
			}
		}
	} else {
		// Reused profiles die with stale Singleton locks when their Chrome
		// is SIGKILLed (timeout/orpan reaps): Chrome then aborts instantly
		// ("avoid profile corruption") and DevTools never comes up. The
		// automation owns this dir exclusively, so drop the stale locks.
		for _, n := range []string{"SingletonLock", "SingletonSocket", "SingletonCookie"} {
			_ = os.Remove(profile + string(os.PathSeparator) + n)
		}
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
		"--disable-sync",
		"--noerrdialogs",
		// Realistic window position: 0,0 + 800x600 is the headless
		// default cluster (screenX=0 + outer==inner is a scored tell).
		"--window-position=120,80",
		// Fake media devices: real profiles have camera/mic; headless
		// reports none and permissions.query diverges (denied without
		// prompt). Fake devices keep the permission surface normal.
		"--use-fake-device-for-media-stream",
		"--use-fake-ui-for-media-stream",
		// Background throttling off: headless pages report hidden and the
		// renderer defers timers, lazy iframes and rAF-driven boots until
		// "visible". Without these, Relay-style sections stay skeleton
		// forever while screenshots (forced compositor pass) look fine.
		"--disable-background-timer-throttling",
		"--disable-backgrounding-occluded-windows",
		"--disable-renderer-backgrounding",
	}
	if headless {
		args = append(args, "--headless=new")
	}
	// Xvfb-headed background runs: force X11 backend. Without it Ozone
	// tries Wayland (fails) or headless-fallback (no window, no input
	// target) even with DISPLAY set. Verified: maps on :42 only with this.
	if o.Display != "" {
		args = append(args, "--ozone-platform=x11")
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
	// Extension loading per build:
	// - CfT/Chromium (unbranded): --load-extension works headless.
	//   ExtensionDir takes precedence (only it loads). REQUIRED:
	//   the dir must contain a real unpacked extension (manifest.json
	//   at top level); a bare/empty dir makes the flag a no-op that
	//   still triggers --disable-extensions-except wiping the copied
	//   profile's own extensions (verified empty dir post-launch).
	// - Branded Chrome: --load-extension is IGNORED ("not allowed in
	//   Google Chrome"). Runs use the profile's own installed
	//   extensions (profile-copy inherits them); ExtensionDir is
	//   skipped entirely.
	if o.ExtensionDir != "" {
		if isUnbranded(bin) {
			if _, err := os.Stat(filepath.Join(o.ExtensionDir, "manifest.json")); err == nil {
				// --load-extension ALONE. Never pair it with
				// --disable-extensions-except=<same dir>: the
				// except-flag suppresses the just-loaded extension
				// (verified: worker never spawns, no prefs entry;
				// without it the worker spawns and registers).
				args = append(args, "--load-extension="+o.ExtensionDir)
			}
		}
	} else if o.NoExtensions {
		// --disable-extensions kills EVERYTHING including policy-installed
		// solver extensions. Scope it: only the profile's own background
		// pages stay off, policy force-installs (CapSolver) still run.
		args = append(args, "--disable-extensions-except=pgojnojmmhpofjgdmaebadhbocahppod")
	}
	var fwd *socksfwd.Forwarder
	if o.ProxyUser != "" && o.ProxyServer != "" {
		// Authenticated proxy: forwarder terminates Chrome's no-auth
		// dialect locally and authenticates upstream.
		upstream := o.ProxyServer
		for _, p := range []string{"socks5://", "socks5h://", "http://", "https://"} {
			upstream = strings.TrimPrefix(upstream, p)
		}
		fwd = &socksfwd.Forwarder{Upstream: upstream, Username: o.ProxyUser, Password: o.ProxyPass}
		if err := fwd.Start(); err != nil {
			return nil, fmt.Errorf("proxy forwarder: %w", err)
		}
		args = append(args, "--proxy-server="+fwd.Addr())
	} else if o.ProxyServer != "" {
		args = append(args, "--proxy-server="+o.ProxyServer)
	}
	// ProxyPAC is a file:// or http(s):// PAC URL. PAC supports inline
	// SOCKS5 creds (user:pass@host:port) where --proxy-server does not
	// parse them reliably. Takes precedence contextually: if both are set
	// the flag wins in Chrome; callers set one.
	if o.ProxyPAC != "" {
		args = append(args, "--proxy-pac-url="+o.ProxyPAC)
	}
	// Escape hatch for waters tests: CHROME_TEST_PROXY="socks5://h:port".
	if tp := os.Getenv("CHROME_TEST_PROXY"); tp != "" {
		args = append(args, "--proxy-server="+tp)
	}

	// Start attempts: a box full of orphaned Chromes (killed parents never
	// reaping them) makes single-shot startup flaky — stale processes hold
	// ports and memory. Retry a few times before giving up.
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(2 * time.Second):
			}
		}
		b, err := startOnce(ctx, bin, args, port, profile, temp, o.Display)
		if err == nil {
			b.fwd = fwd
			return b, nil
		}
		lastErr = err
	}
	if fwd != nil {
		_ = fwd.Close()
	}
	return nil, lastErr
}

func startOnce(ctx context.Context, bin string, args []string, port int, profile string, temp bool, display string) (*Browser, error) {
	cmd := exec.Command(bin, args...)
	// Xvfb-headed runs (fallback B) need a display + no Wayland leak:
	// Ozone prefers WAYLAND_DISPLAY when set and never maps on X.
	if display != "" {
		cmd.Env = append(os.Environ(), "DISPLAY="+display)
		for i, e := range cmd.Env {
			if len(e) > 16 && e[:16] == "WAYLAND_DISPLAY=" {
				cmd.Env = append(cmd.Env[:i], cmd.Env[i+1:]...)
				break
			}
		}
		// Underline variant some compositors set.
		for i, e := range cmd.Env {
			if len(e) > 17 && e[:17] == "WAYLAND_DISPLAY=" {
				cmd.Env = append(cmd.Env[:i], cmd.Env[i+1:]...)
				break
			}
		}
	}
	cmd.Stdout = nil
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
	if b.fwd != nil {
		_ = b.fwd.Close()
		b.fwd = nil
	}
	return nil
}

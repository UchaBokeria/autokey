// Package xvfb owns the headed-run display stack: Xvfb on :42 plus an
// x11vnc viewer bridge on 59043. Load-bearing: headed runs (and only
// headed runs) pass Meta's risk checks — without a live screen the
// browser never starts and nothing works. Code must do exactly what was
// previously done by hand: start-or-attach Xvfb, start-or-attach x11vnc,
// health-check both before browser launch, fail loud if no screen.
//
// Scoping rules (never harm other flows): match processes by EXACT argv
// (Xvfb :42 / x11vnc -display :42), never by bare name; never kill —
// only start when absent. Concurrent runs share the display safely.
package xvfb

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	// Display is the automation screen. Fixed (not per-run): concurrent
	// runs share it safely; per-run displays leak Xvfb processes.
	Display = ":42"
	// Geometry matches the run viewport (1366x768) at 24-bit color.
	Geometry = "1366x768x24"
	// VNCPort serves the display for the operator viewer (Remmina).
	VNCPort = 59043
)

// Ensure starts Xvfb + x11vnc when absent and health-checks both. Safe
// to call from concurrent runs (start-or-attach, never kill). Returns
// nil only when a headed browser can actually start on :42.
func Ensure(ctx context.Context, log func(string, ...any)) error {
	if log == nil {
		log = func(string, ...any) {}
	}
	if err := ensureXvfb(ctx, log); err != nil {
		return err
	}
	if err := ensureVNC(ctx, log); err != nil {
		return err
	}
	return nil
}

// ensureXvfb starts Xvfb :42 unless its socket already answers.
func ensureXvfb(ctx context.Context, log func(string, ...any)) error {
	if displayAlive() {
		log("xvfb: display %s already up", Display)
		return nil
	}
	xvfb, err := exec.LookPath("Xvfb")
	if err != nil {
		return fmt.Errorf("xvfb: Xvfb binary missing (install xorg-server-xvfb): %w", err)
	}
	// Detached: survive our exit (shared across runs); logs to opencode tmp.
	logPath := filepath.Join(os.TempDir(), "opencode", "xvfb42.log")
	_ = os.MkdirAll(filepath.Dir(logPath), 0o755)
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("xvfb log: %w", err)
	}
	defer lf.Close()
	cmd := exec.Command(xvfb, Display, "-screen", "0", Geometry)
	cmd.Stdout, cmd.Stderr = lf, lf
	// New session: no SIGHUP/teardown ties to us.
	cmd.SysProcAttr = detachAttr()
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("xvfb start: %w", err)
	}
	// Release: do NOT Wait (would reap a shared daemon).
	go func() { _ = cmd.Wait() }()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if displayAlive() {
			log("xvfb: started display %s (pid %d)", Display, cmd.Process.Pid)
			return nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return fmt.Errorf("xvfb: display %s never came up (see %s)", Display, logPath)
}

// displayAlive reports whether the X11 socket for :42 exists and accepts
// connections. Socket presence alone is not enough (stale sockets after
// crashes) — dial it.
func displayAlive() bool {
	num := strings.TrimPrefix(Display, ":")
	sock := filepath.Join("/tmp/.X11-unix", "X"+num)
	d, err := net.DialTimeout("unix", sock, 2*time.Second)
	if err != nil {
		return false
	}
	_ = d.Close()
	return true
}

// ensureVNC starts x11vnc bridging :42 to VNCPort unless it answers.
// Viewer-only (operator watches Remmina); the flow never needs it, but
// its absence blinds debugging — warn loudly, never fail the run.
func ensureVNC(ctx context.Context, log func(string, ...any)) error {
	addr := fmt.Sprintf("127.0.0.1:%d", VNCPort)
	if d, err := net.DialTimeout("tcp", addr, 2*time.Second); err == nil {
		_ = d.Close()
		log("xvfb: vnc already on %s", addr)
		return nil
	}
	vnc, err := exec.LookPath("x11vnc")
	if err != nil {
		log("xvfb: warning: x11vnc missing (operator cannot watch; run continues headless-visible)")
		return nil
	}
	logPath := filepath.Join(os.TempDir(), "opencode", "x11vnc43.log")
	_ = os.MkdirAll(filepath.Dir(logPath), 0o755)
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		log("xvfb: warning: vnc log: %v", err)
		return nil
	}
	defer lf.Close()
	// Clean env: x11vnc misdetects Wayland from our session vars and
	// exits ("Wayland sessions only via -rawfb"). Pass DISPLAY only.
	cmd := exec.Command(vnc, "-display", Display, "-localhost", "-nopw",
		"-forever", "-shared", "-rfbport", fmt.Sprintf("%d", VNCPort))
	cmd.Env = []string{"DISPLAY=" + Display, "HOME=" + os.Getenv("HOME"), "PATH=/usr/bin:/bin"}
	cmd.Stdout, cmd.Stderr = lf, lf
	cmd.SysProcAttr = detachAttr()
	if err := cmd.Start(); err != nil {
		log("xvfb: warning: vnc start: %v", err)
		return nil
	}
	go func() { _ = cmd.Wait() }()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if d, err := net.DialTimeout("tcp", addr, 2*time.Second); err == nil {
			_ = d.Close()
			log("xvfb: vnc on %s (viewer: Remmina)", addr)
			return nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	log("xvfb: warning: vnc never came up (see %s)", logPath)
	return nil
}

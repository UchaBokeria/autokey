// Package otpfeed auto-feeds OTP codes to the flow's OTP file with zero
// manual steps: it polls the blackwall inbox DB over SSH (same source as
// the otp-for tool) for fresh mail to the run's email, extracts the code,
// and writes the OTP file the moment it lands. Single command runs go
// signup → key with nobody watching. Stops on context cancel.
package otpfeed

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Watcher polls blackwall's inbox DB for fresh OTP mail to email and
// writes the code to otpPath the instant it appears. Only mail received
// AFTER Start is eligible (stale codes never fed). Stops on ctx cancel.
type Watcher struct {
	Email   string
	OTPPath string
	SSHHost string // default blackwall-direct
	Log     func(string, ...any)
}

// Run blocks until ctx cancels. Writes the OTP file on each fresh code
// (overwrites: the flow consumes-then-deletes per waitOTPFile).
func (w *Watcher) Run(ctx context.Context) error {
	host := w.SSHHost
	if host == "" {
		host = "blackwall-direct"
	}
	log := w.Log
	if log == nil {
		log = func(string, ...any) {}
	}
	start := time.Now().UTC()
	log("otpfeed: watching inbox for %s (since %s)", w.Email, start.Format("15:04:05"))
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		code, err := latestCode(ctx, host, w.Email, start)
		if err != nil {
			log("otpfeed: query: %v", err)
		} else if code != "" {
			if err := os.WriteFile(w.OTPPath, []byte(code+"\n"), 0o644); err != nil {
				log("otpfeed: write: %v", err)
			} else {
				log("otpfeed: fed fresh code (len %d)", len(code))
				// Keep watching: re-login needs a SECOND fresh code.
				// Wait until this one is consumed (file deleted by the
				// flow) before polling again, so we never overwrite a
				// live code with the same one.
				waitConsumed(ctx, w.OTPPath)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// waitConsumed blocks until the OTP file disappears (flow consumed it)
// or ctx cancels. Prevents re-feeding the same code in a tight loop.
func waitConsumed(ctx context.Context, path string) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

// latestCode returns the newest 6-digit code mailed to email after since,
// or "" when none. Queries blackwall's inbox DB directly over SSH (same
// source as the otp-for tool, no manual step).
func latestCode(ctx context.Context, host, email string, since time.Time) (string, error) {
	out, err := sshQuery(ctx, host, email, since)
	if err != nil {
		return "", err
	}
	// Records are one-per-line (otp-query.py strips tabs/newlines), but
	// JOIN defensively: any line without a tab is a body continuation of
	// the previous record (verified 2026-10-21: HTML bodies broke across
	// 4 lines and hid the code from the splitter).
	var records [][2]string
	var curSubject, curBody string
	haveRecord := false
	flush := func() {
		if haveRecord {
			records = append(records, [2]string{curSubject, curBody})
			haveRecord = false
		}
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "\t") {
			flush()
			parts := strings.SplitN(line, "\t", 2)
			curSubject, curBody = parts[0], parts[1]
			haveRecord = true
		} else if haveRecord {
			curBody += " " + line
		}
	}
	flush()
	for _, r := range records {
		if code := extractCode(r[0], r[1]); code != "" {
			return code, nil
		}
	}
	return "", nil
}

// sshQuery runs the deployed otp-query.py on blackwall (positional
// recipient + since args, tab-separated subject/body rows). A script FILE
// is required: multi-line `python3 -c` breaks through the remote shell's
// quoting (verified: syntax error near `(`). Deployed once via scp;
// BatchMode SSH, read-only sqlite.
func sshQuery(ctx context.Context, host, email string, since time.Time) (string, error) {
	cmd := exec.CommandContext(ctx, "ssh", "-o", "ConnectTimeout=10", "-o", "BatchMode=yes",
		host, "python3", "/home/scriptkid/bin/otp-query.py", email, since.UTC().Format("2006-01-02T15:04:05Z"))
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("ssh inbox query: %w", err)
	}
	return string(out), nil
}

// extractCode finds a 6-digit OTP: subject first (use-code mails), then
// "confirmation code NNNNNN" in the stripped body (signup mails).
func extractCode(subject, body string) string {
	for _, tok := range strings.Fields(subject) {
		d := digits(tok)
		if len(d) == 6 {
			return d
		}
	}
	low := strings.ToLower(stripTags(body))
	for _, pre := range []string{"confirmation code", "verification code", "use code"} {
		if i := strings.Index(low, pre); i >= 0 {
			for _, tok := range strings.Fields(low[i+len(pre):]) {
				if d := digits(tok); len(d) >= 4 && len(d) <= 8 {
					return d
				}
			}
		}
	}
	return ""
}

func digits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func stripTags(h string) string {
	var b strings.Builder
	inTag := false
	for _, r := range h {
		switch {
		case r == '<':
			inTag = true
		case r == '>':
			inTag = false
		default:
			if !inTag {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

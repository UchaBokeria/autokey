// Package modal walks modal.com signup → Google auth → Stripe payment →
// CLI token flow → proxy token → shared endpoint, reusing the Meta
// driver's proven techniques (see ../ui): CDP-direct, headed on Xvfb,
// per-run master profile copies, real key events, surface-first waits,
// no reload loops. stdout carries only the JSON receipt.
package modal

import (
	"context"

	"github.com/uchabokeria/autokey/automation/internal/cdp"
	"github.com/uchabokeria/autokey/automation/internal/fivesim"
	"github.com/uchabokeria/autokey/automation/internal/smspool"
)

const signupURL = "https://modal.com/signup"

// Result is the machine-readable receipt (stdout + DB).
type Result struct {
	Email          string `json:"email"`
	Workspace      string `json:"workspace"`
	TOMLPath       string `json:"toml_path,omitempty"`
	CLITokenID     string `json:"cli_token_id,omitempty"`
	CLITokenSecret string `json:"cli_token_secret,omitempty"`
	EndpointName   string `json:"endpoint_name"`
	EndpointURL    string `json:"endpoint_url,omitempty"`
	ProxyTokenID   string `json:"proxy_token_id,omitempty"`
	ProxyTokenSec  string `json:"proxy_token_secret,omitempty"`
	Model          string `json:"model"`
}

// Flow is one run; populated by main().
type Flow struct {
	GoogleEmail string
	GooglePass  string
	KeyName     string

	CardNumber string
	CardExp    string // MM/YY
	CardCVV    string
	CardHolder string
	Address1   string
	City       string
	Postcode   string
	Country    string

	Model string

	ShotDir string
	Until   string // signup|welcome|stripe|cli|done
	Log     func(string, ...any)

	// DevToolsPort is the debugged Chrome's port (enumerating iframe
	// targets for Stripe element filling).
	DevToolsPort int

	// CaptchaKey is the CapSolver API key (image captchas on Google).
	CaptchaKey string
	// NopeKey is the NopeCHA API key (textcaptcha primary).
	NopeKey string
	// Phone is the verification phone number (digits, no country code;
	// Armenia +374 assumed per deployment).
	Phone string
	// FiveSimKey enables fully-automatic SMS verification via 5sim.net:
	// buy a virtual number per run, receive the code via API.
	FiveSimKey string
	// SmsPoolKey enables fully-automatic SMS verification via smspool.net
	// (non-VoIP numbers — Google's preferred kind). Takes precedence.
	SmsPoolKey string
	// SmsPoolCountry/SmsPoolService: SMSPool order parameters ("1"=US,
	// "395"=Google/Gmail).
	SmsPoolCountry string
	SmsPoolService string

	// fivesimOrder tracks the bought activation for the code leg.
	fivesimOrder *fivesim.Order
	// smspoolOrder tracks the SMSPool purchase for the code leg.
	smspoolOrder *smspool.Purchase

	workspace string
	lastWK    string
	lastWS    string
}

// ---------- Flow micro-helpers ----------

func (f *Flow) step(format string, args ...any) { f.log("[step] "+format, args...) }

func (f *Flow) log(format string, args ...any) {
	if f.Log != nil {
		f.Log(format, args...)
	}
}

func (f *Flow) snap(ctx context.Context, s *cdp.Session, tag string) {
	path := f.ShotDir + "/" + tag + ".png"
	if err := s.Screenshot(ctx, path); err != nil {
		f.log("warning: screenshot %s: %v", path, err)
	}
}

func jsq(s string) string {
	out := make([]byte, 0, len(s)+2)
	out = append(out, '\'')
	for _, r := range s {
		switch r {
		case '\\', '\'':
			out = append(out, '\\')
		}
		out = append(out, byte(r))
	}
	return string(append(out, '\''))
}

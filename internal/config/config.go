package config

import (
	"fmt"
	"os"
	"path/filepath"
)

// Paths for the autokey home directory (~/.autoApiKeys).
type Paths struct {
	Home       string
	ConfigFile string
	Secrets    string
	DB         string
	LogsDir    string
}

// HomePaths resolves ~/.autoApiKeys and its children.
func HomePaths() (Paths, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Paths{}, fmt.Errorf("resolve home dir: %w", err)
	}
	base := filepath.Join(home, ".autoApiKeys")
	return Paths{
		Home:       base,
		ConfigFile: filepath.Join(base, "config.yaml"),
		Secrets:    filepath.Join(base, "secrets.env"),
		DB:         filepath.Join(base, "autokey.db"),
		LogsDir:    filepath.Join(base, "logs"),
	}, nil
}

// Config mirrors spec §3 (PROPOSED, frozen at build).
type Config struct {
	Domain      string             `mapstructure:"domain"`
	EmailFormat string             `mapstructure:"email_format"`
	Provider    string             `mapstructure:"provider"` // display hint only; never implicit (no default provider; kripi|onramp|custom)
	Hook        Hook               `mapstructure:"hook"`
	Kripi       Kripi              `mapstructure:"kripi"`
	Onramp      Onramp             `mapstructure:"onramp"`
	Services    map[string]Service `mapstructure:"services"`
	Browserflow Browserflow        `mapstructure:"browserflow"`
	Browser     Browser            `mapstructure:"browser"`
	Cloudflare  CF                 `mapstructure:"cloudflare"`
	Poller      Poller             `mapstructure:"poller"`
	WalletAlert float64            `mapstructure:"wallet_alert_usd"`
}

// Service is one automation target profile (omegameta first).
// BaseURL is the service origin — config per environment, never code.
type Service struct {
	BaseURL string `mapstructure:"base_url"`
}

// Hook holds the hook server security matrix.
type Hook struct {
	Bind      string   `mapstructure:"bind"`
	Port      int      `mapstructure:"port"`
	TokenFile string   `mapstructure:"bearer_token_file"`
	IPAllow   []string `mapstructure:"ip_allowlist"`
	MTLS      bool     `mapstructure:"mtls"`
}

// Kripi holds KripiCard provider defaults.
type Kripi struct {
	BaseURL    string  `mapstructure:"base_url"`
	DefaultBIN string  `mapstructure:"default_bin"`
	DefaultAmt float64 `mapstructure:"default_amount_usd"`
	MintCap    int     `mapstructure:"purchase_cap_per_run"`
}

// Onramp holds Onramp one-time-card defaults.
type Onramp struct {
	Product       string  `mapstructure:"product"` // visa|mastercard|paypal
	AmountUSD     float64 `mapstructure:"amount_usd"`
	DepositTicker string  `mapstructure:"deposit_ticker"`
}

// CF holds Cloudflare Email Routing settings.
type CF struct {
	ZoneID     string `mapstructure:"zone_id"`
	WorkerName string `mapstructure:"worker_name"`
}

// Poller holds the Gmail fallback poller settings.
type Poller struct {
	Enabled  bool `mapstructure:"gmail_fallback_enabled"`
	Interval int  `mapstructure:"interval_sec"`
}

// Browserflow holds automation framework settings (grand-plan #1).
type Browserflow struct {
	// MaxParallel caps concurrent browser runs (default 1; raise deliberately).
	MaxParallel int `mapstructure:"max_parallel"`
	// CaptchaStrategy: pause-manual (default) | abort-quarantine | backoff-retry.
	CaptchaStrategy string `mapstructure:"captcha_strategy"`
	// ProfilePhoto is a local image path uploaded at the "upload photo"
	// onboarding step (verified on live: JPEG accepted, asked once per
	// account). Empty = skip the step. Asked at setup, changeable via CLI.
	ProfilePhoto string `mapstructure:"profile_photo"`
}

// Browser holds optional residential egress for browser traffic only.
// API/mail/direct stay direct. Empty ProxyURL disables.
// ProxyURL carries server only (socks5://host:port) — Chrome can't parse
// inline userinfo; ProxyUser/ProxyPass arrive via CDP Fetch.authChallengeResponse.
// ProxyPass lives in secrets.env as PROXY_PASS (0600, never logged).
type Browser struct {
	ProxyURL  string `mapstructure:"proxy_url"`
	ProxyUser string `mapstructure:"proxy_user"`
	ProxyPass string `mapstructure:"proxy_pass"`
}

// Defaults returns the default configuration.
func Defaults() Config {
	return Config{
		Domain:      "example.com",
		EmailFormat: "mmmDDMMYYYY-rand4",
		Provider:    "",
		Hook: Hook{
			Bind:      "127.0.0.1",
			Port:      8765,
			TokenFile: "secrets.env",
		},
		Kripi: Kripi{
			BaseURL:    "https://appapi.kripicard.com",
			DefaultBIN: "539502",
			DefaultAmt: 20,
			MintCap:    3,
		},
		Onramp: Onramp{
			Product: "mastercard", AmountUSD: 5,
			DepositTicker: "polygon/usdt",
		},
		Cloudflare:  CF{WorkerName: "autokey-inbox"},
		Poller:      Poller{Enabled: true, Interval: 60},
		Browserflow: Browserflow{MaxParallel: 1, CaptchaStrategy: "pause-manual"},
		WalletAlert: 50,
	}
}

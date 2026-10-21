package cmd

import (
	"github.com/spf13/cobra"
	"github.com/uchabokeria/autokey/internal/dashboard"
	"github.com/uchabokeria/autokey/internal/onramp"
	"github.com/uchabokeria/autokey/internal/ui"
)

var (
	dashboardBind string
	dashboardPort int
)

var dashboardCmd = &cobra.Command{
	Use:   "dashboard",
	Short: "Serve the web dashboard (SPA + JSON API)",
	RunE: func(cmd *cobra.Command, args []string) error {
		a, err := loadApp()
		if err != nil {
			return err
		}
		defer a.close()
		sec := secretsFromFile(a.paths.Secrets)
		bind := dashboardBind
		if bind == "" {
			bind = a.cfg.Hook.Bind
		}
		port := dashboardPort
		if port == 0 {
			port = a.cfg.Hook.Port + 1
		}
		services := map[string]any{}
		for name, svc := range a.cfg.Services {
			services[name] = map[string]any{"base_url": svc.BaseURL}
		}
		s := &dashboard.Server{
			DB: a.sqldb, Bind: bind, Port: port,
			Bearer: sec["HOOK_BEARER"], AllowIP: a.cfg.Hook.IPAllow,
			LogFile: a.paths.LogsDir + "/autokey.jsonl",
			Onramp:  onramp.New(),
			Version: version,
			CustomKey: func() string {
				return secretsFromFile(a.paths.Secrets)["CUSTOM_CARD_KEY"]
			},
			// Operator-visible only: paths, services, strategies.
			// Secret values never leave secrets.env (presence booleans).
			ConfigView: map[string]any{
				"version": version,
				"paths": map[string]any{
					"home": a.paths.Home, "config": a.paths.ConfigFile,
					"db": a.paths.DB, "logs": a.paths.LogsDir,
				},
				"secrets_present": map[string]any{
					"HOOK_BEARER": sec["HOOK_BEARER"] != "", "CUSTOM_CARD_KEY": sec["CUSTOM_CARD_KEY"] != "",
					"CF_API_TOKEN": sec["CF_API_TOKEN"] != "", "KRIPI_API_KEY": sec["KRIPI_API_KEY"] != "",
					"GMAIL_APP_PASSWORD": sec["GMAIL_APP_PASSWORD"] != "",
					"TWOCAPTCHA_KEY":     sec["TWOCAPTCHA_KEY"] != "",
					"CAPSOLVER_KEY":      sec["CAPSOLVER_KEY"] != "",
					"NOPECHA_KEY":        sec["NOPECHA_KEY"] != "",
				},
				"domain": a.cfg.Domain, "provider_hint": a.cfg.Provider,
				"hook":     map[string]any{"bind": a.cfg.Hook.Bind, "port": a.cfg.Hook.Port},
				"services": services,
				"browser": map[string]any{
					"proxy_set": a.cfg.Browser.ProxyURL != "",
					// Presence only: URL/user visible, password never leaves secrets.
					"proxy_url":  a.cfg.Browser.ProxyURL,
					"proxy_user": a.cfg.Browser.ProxyUser,
					"proxy_pass": sec["PROXY_PASS"] != "",
				},
				"browserflow": map[string]any{
					"max_parallel":     a.cfg.Browserflow.MaxParallel,
					"captcha_strategy": a.cfg.Browserflow.CaptchaStrategy,
					"profile_photo":    a.cfg.Browserflow.ProfilePhoto,
				},
			},
		}
		ui.Banner()
		ui.Ok("dashboard on http://%s:%d (same bearer as hook)", bind, port)
		return s.Serve(a.ctx)
	},
}

func init() {
	dashboardCmd.Flags().StringVar(&dashboardBind, "bind", "", "bind address (default hook.bind)")
	dashboardCmd.Flags().IntVar(&dashboardPort, "port", 0, "port (default hook.port+1)")
	rootCmd.AddCommand(dashboardCmd)
}

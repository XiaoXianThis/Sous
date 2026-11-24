// Package cloudsvc is the Sous cloud service (decision 0035): accounts with
// email codes or GitHub, device login for the desktop (OAuth 2.0 device
// authorization grant), a metered OpenAI-compatible model gateway and an
// end-to-end encrypted inbox that stores webhook and mail deliveries until
// the owner's desktop collects them. It keeps its own SQLite database and
// shares nothing with a workspace Hub. The contract is
// docs/api/core-cloud-service.md.
package cloudsvc

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the operator's cloud.yaml. Secrets are never written in it:
// each *_env field names an environment variable that holds the value.
type Config struct {
	Listen    string `yaml:"listen"`     // default 127.0.0.1:8790 (behind the HTTPS proxy)
	PublicURL string `yaml:"public_url"` // browser origin, https://cloud.example.com
	DataDir   string `yaml:"data_dir"`
	// TrustProxy takes the client address from the last X-Forwarded-For
	// hop. Turn it on only behind a proxy that sets the header (Caddy).
	TrustProxy bool `yaml:"trust_proxy"`

	Mail   MailConfig   `yaml:"mail"`
	GitHub GitHubConfig `yaml:"github"`
	Quota  QuotaConfig  `yaml:"quota"`
	Models []ModelRoute `yaml:"models"`
	Inbox  InboxConfig  `yaml:"inbox"`
}

type MailConfig struct {
	// Mode is "log" (development: codes go to the server log) or "smtp".
	Mode        string `yaml:"mode"`
	From        string `yaml:"from"`
	Host        string `yaml:"host"`
	Port        int    `yaml:"port"` // 587 (STARTTLS) or 465 (TLS)
	Username    string `yaml:"username"`
	PasswordEnv string `yaml:"password_env"`
}

type GitHubConfig struct {
	ClientID        string `yaml:"client_id"` // empty turns GitHub login off
	ClientSecretEnv string `yaml:"client_secret_env"`
	// Endpoints, overridable for tests and GitHub Enterprise.
	AuthURL  string `yaml:"auth_url"`
	TokenURL string `yaml:"token_url"`
	APIURL   string `yaml:"api_url"`
}

type QuotaConfig struct {
	FreeWeeklyTokens int64 `yaml:"free_weekly_tokens"` // default 2,000,000
	MaxOutputTokens  int   `yaml:"max_output_tokens"`  // per answer, default 16384
	RequestsPerMin   int   `yaml:"requests_per_minute"`
}

// ModelRoute is one model the gateway offers. The first is the default for
// requests that name an unknown model.
type ModelRoute struct {
	ID        string `yaml:"id"`   // what the desktop asks for, e.g. sous-default
	Kind      string `yaml:"kind"` // provider kind: openai-chat, openai-responses, anthropic, mock
	BaseURL   string `yaml:"base_url"`
	APIKeyEnv string `yaml:"api_key_env"`
	Model     string `yaml:"model"` // upstream model id
	Effort    string `yaml:"effort"`
}

type InboxConfig struct {
	// MailDomain enables inbound mail addresses p-<token>@<mail_domain>.
	MailDomain string `yaml:"mail_domain"`
	// MailSecretEnv names the shared secret the mail provider's inbound
	// webhook must present.
	MailSecretEnv string `yaml:"mail_secret_env"`
	RetentionDays int    `yaml:"retention_days"` // default 30
	MaxItems      int    `yaml:"max_items"`      // per inbox, default 1000
}

// LoadConfig reads and validates cloud.yaml.
func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	d := yaml.NewDecoder(strings.NewReader(string(raw)))
	d.KnownFields(true)
	if err := d.Decode(&c); err != nil {
		return nil, fmt.Errorf("cloud config: %w", err)
	}
	return &c, c.Validate()
}

// Validate fills defaults and checks the configuration.
func (c *Config) Validate() error {
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8790"
	}
	c.PublicURL = strings.TrimRight(c.PublicURL, "/")
	u, err := url.Parse(c.PublicURL)
	if err != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.User != nil {
		return errors.New("cloud config: public_url must be an origin such as https://cloud.example.com")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopbackHost(u.Hostname())) {
		return errors.New("cloud config: public_url must use https (http only on loopback for development)")
	}
	if c.DataDir == "" {
		return errors.New("cloud config: data_dir is required")
	}
	switch c.Mail.Mode {
	case "log":
	case "smtp":
		if c.Mail.Host == "" || c.Mail.From == "" {
			return errors.New("cloud config: mail.smtp needs host and from")
		}
		if c.Mail.Port == 0 {
			c.Mail.Port = 587
		}
	default:
		return errors.New(`cloud config: mail.mode must be "log" or "smtp"`)
	}
	if c.GitHub.ClientID != "" {
		if c.GitHub.ClientSecretEnv == "" {
			return errors.New("cloud config: github.client_secret_env is required with client_id")
		}
		if c.GitHub.AuthURL == "" {
			c.GitHub.AuthURL = "https://github.com/login/oauth/authorize"
		}
		if c.GitHub.TokenURL == "" {
			c.GitHub.TokenURL = "https://github.com/login/oauth/access_token"
		}
		if c.GitHub.APIURL == "" {
			c.GitHub.APIURL = "https://api.github.com"
		}
	}
	if c.Quota.FreeWeeklyTokens == 0 {
		c.Quota.FreeWeeklyTokens = 2_000_000
	}
	if c.Quota.MaxOutputTokens <= 0 {
		c.Quota.MaxOutputTokens = 16384
	}
	if c.Quota.RequestsPerMin <= 0 {
		c.Quota.RequestsPerMin = 60
	}
	seen := map[string]bool{}
	for i, m := range c.Models {
		if m.ID == "" || m.Kind == "" || m.Model == "" || seen[m.ID] {
			return fmt.Errorf("cloud config: models[%d] needs a unique id, kind and model", i)
		}
		seen[m.ID] = true
	}
	if c.Inbox.RetentionDays <= 0 {
		c.Inbox.RetentionDays = 30
	}
	if c.Inbox.MaxItems <= 0 {
		c.Inbox.MaxItems = 1000
	}
	if c.Inbox.MailDomain != "" && c.Inbox.MailSecretEnv == "" {
		return errors.New("cloud config: inbox.mail_secret_env is required with mail_domain")
	}
	return nil
}

func (c *Config) secure() bool { return strings.HasPrefix(c.PublicURL, "https://") }

func (c *Config) retention() time.Duration {
	return time.Duration(c.Inbox.RetentionDays) * 24 * time.Hour
}

func isLoopbackHost(h string) bool {
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

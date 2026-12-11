package auth

import (
	"flag"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// GitHubIssuer is the GitHub Actions OIDC issuer.
const GitHubIssuer = "https://token.actions.githubusercontent.com"

// DefaultAudience is the OIDC audience glbx-ci services accept.
const DefaultAudience = "glbx-ci"

// ServiceOptions configures authentication of one glbx-ci service.
type ServiceOptions struct {
	Service         string // "rdzv" or "ui"
	KeyFile         string
	AdminTokensFile string
	Insecure        bool
	OIDCIssuer      string
	OIDCAudience    string
	AllowRepos      string // comma-separated owner/repo patterns
	TokenTTL        time.Duration
}

// Register adds the options' flags.
func (o *ServiceOptions) Register(fs *flag.FlagSet) {
	fs.StringVar(&o.KeyFile, "signing-key-file", "", "file holding the token signing key (created if missing; default: random per process)")
	fs.StringVar(&o.AdminTokensFile, "admin-tokens-file", "", "file with static admin bearer tokens, one per line")
	fs.BoolVar(&o.Insecure, "insecure", false, "disable authentication entirely (local development only)")
	fs.StringVar(&o.OIDCIssuer, "oidc-issuer", GitHubIssuer, "trusted OIDC issuer for the token exchange (empty disables the exchange)")
	fs.StringVar(&o.OIDCAudience, "oidc-audience", DefaultAudience, "required OIDC audience")
	fs.StringVar(&o.AllowRepos, "allow-repos", "", "comma-separated repository patterns (path.Match, e.g. gardenlinux/*) allowed to start runs")
	fs.DurationVar(&o.TokenTTL, "token-ttl", 12*time.Hour, "lifetime of issued run tokens")
}

// Build creates the authenticator and, if configured, the exchange handler.
func (o *ServiceOptions) Build() (*Authenticator, http.Handler, error) {
	var key []byte
	var err error
	if o.KeyFile != "" {
		if key, err = LoadOrCreateKey(o.KeyFile); err != nil {
			return nil, nil, err
		}
	} else {
		key = RandomKey()
	}
	signer, err := NewSigner(o.Service, key)
	if err != nil {
		return nil, nil, err
	}
	a := &Authenticator{Signer: signer, Insecure: o.Insecure}
	if o.AdminTokensFile != "" {
		if a.Static, err = LoadStaticTokens(o.AdminTokensFile); err != nil {
			return nil, nil, err
		}
	}
	var ex http.Handler
	if o.OIDCIssuer != "" {
		var repos []string
		for _, r := range strings.Split(o.AllowRepos, ",") {
			if r = strings.TrimSpace(r); r != "" {
				repos = append(repos, r)
			}
		}
		if len(repos) == 0 && !o.Insecure {
			return nil, nil, fmt.Errorf("--allow-repos is required when the OIDC exchange is enabled (or pass --oidc-issuer='')")
		}
		ex = &Exchanger{
			Verifier: &OIDCVerifier{Issuer: o.OIDCIssuer, Audience: o.OIDCAudience},
			Policy:   Policy{Repositories: repos},
			Signer:   signer,
			TokenTTL: o.TokenTTL,
		}
	}
	return a, ex, nil
}

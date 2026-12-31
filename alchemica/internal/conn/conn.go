// Package conn holds each person's Jira and GitHub clients: one per company they have
// credentials for.
package conn

import (
	"context"
	"net/http"
	"sync"

	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/creds"
	"github.com/code-alchemica/alchemica/internal/github"
	"github.com/code-alchemica/alchemica/internal/jira"
	"github.com/code-alchemica/alchemica/internal/store"
)

// Credentials says which tokens a person uses in a company: nil when they have none there.
type Credentials interface {
	Jira(userID string, ws *config.Workspace) *creds.JiraAuth
	GitHub(userID string, ws *config.Workspace) creds.Token
}

// EnvCredentials is personal mode: everyone uses the company tokens configured in .env /
// alchemica.toml.
type EnvCredentials struct{}

// Jira implements Credentials.
func (EnvCredentials) Jira(_ string, ws *config.Workspace) *creds.JiraAuth {
	if !ws.JiraEnabled() {
		return nil
	}
	return &creds.JiraAuth{Token: creds.Static(ws.JiraToken), Email: ws.JiraEmail, CloudID: ws.JiraCloudID}
}

// GitHub implements Credentials.
func (EnvCredentials) GitHub(_ string, ws *config.Workspace) creds.Token {
	if !ws.GitHubEnabled() {
		return nil
	}
	return creds.Static(ws.GitHubToken)
}

// NoCredentials is group mode before people connect their own accounts: nobody borrows the
// company tokens.
type NoCredentials struct{}

// Jira implements Credentials.
func (NoCredentials) Jira(string, *config.Workspace) *creds.JiraAuth { return nil }

// GitHub implements Credentials.
func (NoCredentials) GitHub(string, *config.Workspace) creds.Token { return nil }

// Transports pick how requests reach each company's Jira and GitHub: nil (or a nil result) is
// the network. Tests and the demo answer them in-process.
type Transports struct {
	Jira   func(ws *config.Workspace) http.RoundTripper
	GitHub func(ws *config.Workspace) http.RoundTripper
}

// Connections are one person's clients. Only companies with credentials for them get a client.
type Connections struct {
	UserID   string
	Jira     map[string]*jira.Client   // workspace id -> client
	GitHub   map[string]*github.Client // workspace id -> client
	ghTokens map[string]creds.Token
}

// New builds a person's clients for every company in s.
func New(s *config.Settings, userID string, c Credentials, t Transports) *Connections {
	if c == nil {
		c = EnvCredentials{}
	}
	out := &Connections{UserID: userID, Jira: map[string]*jira.Client{}, GitHub: map[string]*github.Client{}, ghTokens: map[string]creds.Token{}}
	for _, ws := range s.Workspaces {
		if auth := c.Jira(userID, ws); auth != nil {
			var rt http.RoundTripper
			if t.Jira != nil {
				rt = t.Jira(ws)
			}
			out.Jira[ws.ID] = jira.New(ws, auth, rt)
		}
		if token := c.GitHub(userID, ws); token != nil {
			var rt http.RoundTripper
			if t.GitHub != nil {
				rt = t.GitHub(ws)
			}
			out.ghTokens[ws.ID] = token
			out.GitHub[ws.ID] = github.New(ws, token, rt)
		}
	}
	return out
}

// GitHubToken is a current GitHub token for git clone and push in this company, or "" (ssh, or a
// local mirror).
func (c *Connections) GitHubToken(ctx context.Context, ws *config.Workspace) (string, error) {
	token, ok := c.ghTokens[ws.ID]
	if !ok {
		return "", nil
	}
	return token(ctx, false)
}

// Factory builds and keeps each person's Connections.
type Factory struct {
	s     *config.Settings
	creds Credentials
	t     Transports
	fixed *Connections

	mu    sync.Mutex
	cache map[string]*Connections
}

// NewFactory makes clients from these credentials (nil: the company tokens of personal mode).
func NewFactory(s *config.Settings, c Credentials, t Transports) *Factory {
	if c == nil {
		c = EnvCredentials{}
	}
	return &Factory{s: s, creds: c, t: t, cache: map[string]*Connections{}}
}

// Fixed is a factory where everyone shares one set of clients (the CLI, simple setups).
func Fixed(c *Connections) *Factory { return &Factory{fixed: c, cache: map[string]*Connections{}} }

// ForUser returns a person's clients.
func (f *Factory) ForUser(userID string) *Connections {
	if f.fixed != nil {
		return f.fixed
	}
	if userID == "" {
		userID = store.LocalUserID
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.cache[userID]
	if !ok {
		c = New(f.s, userID, f.creds, f.t)
		f.cache[userID] = c
	}
	return c
}

// Forget drops a person's clients (after they connect or disconnect an account).
func (f *Factory) Forget(userID string) {
	if f.fixed != nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.cache, userID)
}

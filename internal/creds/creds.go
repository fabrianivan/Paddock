// Package creds is where Jira and GitHub tokens come from, and how requests carry them.
//
// Clients never hold a token: they ask a Token for one on every request, so a provider can
// refresh expiring OAuth tokens. Personal mode uses the company tokens from .env / alchemica.toml;
// the group server (phase P3) plugs in each person's own connected accounts behind the same
// interface.
package creds

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
)

// Token returns a current token; refresh asks for a new one (after the old one was refused).
type Token func(ctx context.Context, refresh bool) (string, error)

// Static is a Token that never changes.
func Static(token string) Token {
	return func(context.Context, bool) (string, error) { return token, nil }
}

// JiraAuth is how to sign in to one Jira site.
type JiraAuth struct {
	Token   Token
	Email   string // set: Basic auth with an API token; empty: Bearer (OAuth, or a Data Center PAT)
	CloudID string // set: call Jira Cloud through api.atlassian.com/ex/jira/<cloud id>
}

// Transport signs each request with a token from the provider and, on a 401, asks for a fresh
// token and tries once more, unless the token stayed the same (a static token can't get better
// by retrying).
type Transport struct {
	Base  http.RoundTripper // nil: http.DefaultTransport
	Token Token
	Email string // set: Basic auth as email:token; empty: Bearer token
}

func (t *Transport) base() http.RoundTripper {
	if t.Base != nil {
		return t.Base
	}
	return http.DefaultTransport
}

func (t *Transport) sign(req *http.Request, token string) *http.Request {
	out := req.Clone(req.Context())
	if t.Email != "" {
		out.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(t.Email+":"+token)))
	} else {
		out.Header.Set("Authorization", "Bearer "+token)
	}
	return out
}

// RoundTrip implements http.RoundTripper.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	token, err := t.Token(req.Context(), false)
	if err != nil {
		closeBody(req)
		return nil, err
	}
	resp, err := t.base().RoundTrip(t.sign(req, token))
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	fresh, err := t.Token(req.Context(), true)
	if err != nil || fresh == token {
		return resp, nil // the refusal stands
	}
	retry := t.sign(req, fresh)
	if req.Body != nil && req.Body != http.NoBody {
		if req.GetBody == nil {
			return resp, nil // the body can't be sent twice
		}
		body, err := req.GetBody()
		if err != nil {
			return resp, nil
		}
		retry.Body = body
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10)) // so the connection can be reused
	resp.Body.Close()
	return t.base().RoundTrip(retry)
}

func closeBody(req *http.Request) {
	if req.Body != nil {
		req.Body.Close()
	}
}

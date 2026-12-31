package creds

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type handlerFunc func(w http.ResponseWriter, r *http.Request)

func (f handlerFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	f(w, r)
	return w.Result(), nil
}

// A refused token is refreshed once and the request sent again, body and all.
func TestRetryOn401KeepsTheBody(t *testing.T) {
	var bodies, auths []string
	tr := &Transport{
		Base: handlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var raw []byte
			if r.Body != nil {
				raw, _ = io.ReadAll(r.Body)
			}
			bodies, auths = append(bodies, string(raw)), append(auths, r.Header.Get("Authorization"))
			if r.Header.Get("Authorization") == "Bearer old" {
				w.WriteHeader(401)
			}
		}),
		Token: func(_ context.Context, refresh bool) (string, error) {
			if refresh {
				return "new", nil
			}
			return "old", nil
		},
	}
	req, _ := http.NewRequest("POST", "https://x.test/a", strings.NewReader(`{"a": 1}`))
	resp, err := tr.RoundTrip(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("%v %v", resp, err)
	}
	if strings.Join(auths, ",") != "Bearer old,Bearer new" || strings.Join(bodies, ",") != `{"a": 1},{"a": 1}` {
		t.Errorf("%v %v", auths, bodies)
	}
	if req.Header.Get("Authorization") != "" {
		t.Error("the caller's request is left as it was")
	}
	// Basic auth with an email
	basic := &Transport{Base: tr.Base, Token: Static("tok"), Email: "me@acme.test"}
	req, _ = http.NewRequest("GET", "https://x.test/a", nil)
	basic.RoundTrip(req)
	if auths[len(auths)-1] != "Basic bWVAYWNtZS50ZXN0OnRvaw==" {
		t.Errorf("%q", auths[len(auths)-1])
	}
}

// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openriti-platform/ecosystem-modules/cloud-auth/internal/core"
)

const (
	scope               = "https://ossrdbms-aad.database.windows.net/.default"
	entraToken          = "eyJ0eXAiOiJKV1Qi.eyJhdWQiOiJ4In0.c2ln-X_9"
	serviceAccountToken = "eyJhbGciOiJSUzI1.eyJzdWIiOiJzYSJ9.c2FzaWc"
)

// fakeEntra answers token requests with status and body, and records them.
type fakeEntra struct {
	status   int
	body     string
	requests []url.Values
}

func (e *fakeEntra) Do(r *http.Request) (*http.Response, error) {
	status, body := http.StatusOK, ""
	tenant := "https://" + r.URL.Host + "/my-tenant"
	switch {
	case strings.HasSuffix(r.URL.Path, "/discovery/instance"):
		body = `{"metadata": [{"preferred_network": "` + r.URL.Host + `", "preferred_cache": "` + r.URL.Host + `",
			"aliases": ["` + r.URL.Host + `"]}]}`
	case strings.HasSuffix(r.URL.Path, "/openid-configuration"):
		body = `{"issuer": "` + tenant + `/v2.0", "authorization_endpoint": "` + tenant + `/authorize",
			"token_endpoint": "` + tenant + `/token"}`
	default:
		form, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		values, err := url.ParseQuery(string(form))
		if err != nil {
			return nil, err
		}
		e.requests = append(e.requests, values)
		status, body = e.status, e.body
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

// setEnv sets what the workload identity webhook does.
func setEnv(t *testing.T) {
	file := filepath.Join(t.TempDir(), "service-account-token")
	if err := os.WriteFile(file, []byte(serviceAccountToken), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AZURE_CLIENT_ID", "my-client")
	t.Setenv("AZURE_TENANT_ID", "my-tenant")
	t.Setenv("AZURE_FEDERATED_TOKEN_FILE", file)
	t.Setenv("AZURE_AUTHORITY_HOST", "")
}

func load(t *testing.T, cloud Cloud, scopes ...string) (*core.Config, error) {
	config := "tokenFiles:\n"
	for _, s := range scopes {
		config += "  - path: " + filepath.Join(t.TempDir(), "token") + "\n    accessToken: {scope: " + s + "}\n"
	}
	file := filepath.Join(t.TempDir(), "cloud-auth.yaml")
	if err := os.WriteFile(file, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return core.Load([]string{"CLOUDAUTH_CONFIG_FILE=" + file}, cloud)
}

func source(t *testing.T, entra *fakeEntra) core.TokenSource {
	cfg, err := load(t, Cloud{transport: entra}, scope)
	if err != nil {
		t.Fatal(err)
	}
	return cfg.TokenFiles[0].Source
}

func TestFetch(t *testing.T) {
	setEnv(t)
	entra := &fakeEntra{status: http.StatusOK,
		body: `{"token_type": "Bearer", "expires_in": 86400, "refresh_in": 43200, "access_token": "` + entraToken + `"}`}
	src := source(t, entra)

	tok, err := src.Fetch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if tok.Value != entraToken {
		t.Errorf("token = %q", tok.Value)
	}
	if left := time.Until(tok.Expiry).Round(time.Minute); left != 24*time.Hour {
		t.Errorf("expires in %v, want 24h", left)
	}
	if hint := time.Until(tok.RefreshOn).Round(time.Minute); hint != 12*time.Hour {
		t.Errorf("refresh hint in %v, want 12h", hint)
	}
	for name, want := range map[string]string{
		"client_id": "my-client", "client_assertion": serviceAccountToken, "grant_type": "client_credentials",
	} {
		if got := entra.requests[0].Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if got := entra.requests[0].Get("scope"); !strings.Contains(got, scope) {
		t.Errorf("scope = %q, want %q in it", got, scope)
	}

	if again, err := src.Fetch(t.Context()); err != nil || again.Value != entraToken {
		t.Errorf("second fetch: %q, %v", again.Value, err)
	}
	if n := len(entra.requests); n != 1 {
		t.Errorf("%d requests for 2 fetches, want the second from the SDK's cache", n)
	}
}

func TestFetchErrors(t *testing.T) {
	for _, tt := range []struct {
		name, body string
		status     int
		noFile     bool
		code, want string
	}{
		{name: "Entra's error", status: 401,
			body: `{"error": "invalid_client", "error_codes": [700213],
				"error_description": "AADSTS700213: No matching federated identity record found.\r\nTrace ID: 1"}`,
			code: "AADSTS700213",
			want: "Entra answered 401: AADSTS700213: No matching federated identity record found. Trace ID: 1"},
		{name: "a proxy's page that quotes the request", status: 403,
			body: "<html>\nblocked by proxy: " + serviceAccountToken + "\n</html>", want: "blocked by proxy: [token removed]"},
		{name: "broken JSON with the token in it", status: 200,
			body: `{"token_type": "Bearer", "access_token": "` + entraToken + `",`, want: "[token removed]"},
		{name: "no expires_in, and a token that isn't a JWT", status: 200,
			body: `{"token_type": "Bearer", "access_token": "opaque-token"}`, want: `"access_token": "[token removed]"`},
		{name: "no service account token", noFile: true, want: "no such file"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setEnv(t)
			if tt.noFile {
				t.Setenv("AZURE_FEDERATED_TOKEN_FILE", filepath.Join(t.TempDir(), "missing"))
			}
			_, err := source(t, &fakeEntra{status: tt.status, body: tt.body}).Fetch(t.Context())
			if err == nil {
				t.Fatal("want an error")
			}
			msg := err.Error()
			if !strings.Contains(msg, tt.want) {
				t.Errorf("got %q, want %q in it", msg, tt.want)
			}
			if strings.Contains(msg, "\n") {
				t.Errorf("more than one line: %q", msg)
			}
			for _, part := range []string{"eyJ", "c2ln", "c2FzaWc", "opaque"} {
				if strings.Contains(msg, part) {
					t.Errorf("a token is in the error: %q", msg)
				}
			}
			var cloudErr *core.CloudError
			if errors.As(err, &cloudErr) != (tt.code != "") || cloudErr != nil && cloudErr.Code != tt.code {
				t.Errorf("code = %+v, want %q", cloudErr, tt.code)
			}
		})
	}
}

func TestStartupListsMissingEnvOnce(t *testing.T) {
	setEnv(t)
	t.Setenv("AZURE_CLIENT_ID", "")
	t.Setenv("AZURE_TENANT_ID", "")
	_, err := load(t, Cloud{}, scope, scope, "https://storage.azure.com")
	if err == nil {
		t.Fatal("want an error")
	}
	msg := err.Error()
	if n := strings.Count(msg, "not set: AZURE_CLIENT_ID, AZURE_TENANT_ID;"); n != 1 {
		t.Errorf("missing variables named %d times, want once:\n%s", n, msg)
	}
	if want := `tokenFiles[2]: accessToken: scope "https://storage.azure.com" must end in /.default`; !strings.Contains(msg, want) {
		t.Errorf("want %q in:\n%s", want, msg)
	}
}

func TestStartupRejectsABadTenant(t *testing.T) {
	setEnv(t)
	t.Setenv("AZURE_TENANT_ID", "not/a/tenant")
	if _, err := load(t, Cloud{}, scope); err == nil || !strings.Contains(err.Error(), "invalid tenantID") {
		t.Errorf("got %v, want an invalid tenant ID error", err)
	}
}

// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFetch(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "azure-identity-token")
	if err := os.WriteFile(tokenFile, []byte("sa-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = r.ParseForm()
		if r.URL.Path != "/tenant-1/oauth2/v2.0/token" ||
			r.Form.Get("grant_type") != "client_credentials" ||
			r.Form.Get("client_id") != "client-1" ||
			r.Form.Get("scope") != "https://ossrdbms-aad.database.windows.net/.default" ||
			r.Form.Get("client_assertion_type") != "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" ||
			r.Form.Get("client_assertion") != "sa-jwt" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_request","error_description":"AADSTS900144: unexpected request ` + r.URL.Path + `\r\nTrace ID: x"}`))
			return
		}
		_, _ = w.Write([]byte(`{"token_type":"Bearer","expires_in":3599,"access_token":"eyJ0eXAi"}`))
	}))
	defer srv.Close()

	s, err := FromEnv(env{
		"AZURE_CLIENT_ID": "client-1", "AZURE_TENANT_ID": "tenant-1",
		"AZURE_FEDERATED_TOKEN_FILE": tokenFile, "AZURE_AUTHORITY_HOST": srv.URL + "/",
	}.get)
	if err != nil {
		t.Fatal(err)
	}
	scope := "https://ossrdbms-aad.database.windows.net/.default"
	tok, err := s.Fetch(context.Background(), "scope", scope)
	if err != nil {
		t.Fatal(err)
	}
	if tok.Value != "eyJ0eXAi" || time.Until(tok.Expiry) < 59*time.Minute {
		t.Errorf("token %+v", tok)
	}
	if _, err := s.Fetch(context.Background(), "scope", scope); err != nil || calls != 2 {
		t.Errorf("second fetch: %v, %d calls; every fetch must reach Entra", err, calls)
	}

	_, err = s.Fetch(context.Background(), "scope", "https://other/.default")
	if err == nil || !strings.Contains(err.Error(), "invalid_request: AADSTS900144") || strings.Contains(err.Error(), "Trace ID") {
		t.Errorf("error: %v", err)
	}
}

func TestFromEnvNamesMissingVars(t *testing.T) {
	_, err := FromEnv(env{"AZURE_TENANT_ID": "t"}.get)
	if err == nil || !strings.Contains(err.Error(), "AZURE_CLIENT_ID, AZURE_FEDERATED_TOKEN_FILE not set") {
		t.Errorf("error: %v", err)
	}
}

func TestCheck(t *testing.T) {
	s := &Source{}
	if err := s.Check("scope", "https://redis.azure.com/.default"); err != nil {
		t.Error(err)
	}
	if err := s.Check("scope", "https://redis.azure.com"); err == nil {
		t.Error("want an error for a scope without /.default")
	}
	if err := s.Check("rds", map[string]any{"host": "h"}); err == nil {
		t.Error("want an error for the rds kind")
	}
}

type env map[string]string

func (e env) get(k string) string { return e[k] }

// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

// Package azure exchanges the pod's ServiceAccount token for Entra ID tokens
// (RFC 7523 client assertion), as Azure Workload Identity sets it up.
package azure

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/openchoreo/community-modules/cloud-auth-azure/internal/plugin"
)

// Source reads the AZURE_* env vars the workload identity webhook injects.
type Source struct {
	ClientID      string
	TenantID      string
	TokenFile     string // AZURE_FEDERATED_TOKEN_FILE, re-read on each fetch since kubelet rotates it
	AuthorityHost string
	HTTP          *http.Client
}

// FromEnv builds a Source; the error names every missing env var. The Source
// is returned either way, so the config can still be checked.
func FromEnv(getenv func(string) string) (*Source, error) {
	s := &Source{
		ClientID:      getenv("AZURE_CLIENT_ID"),
		TenantID:      getenv("AZURE_TENANT_ID"),
		TokenFile:     getenv("AZURE_FEDERATED_TOKEN_FILE"),
		AuthorityHost: getenv("AZURE_AUTHORITY_HOST"),
		HTTP:          &http.Client{Timeout: 30 * time.Second},
	}
	if s.AuthorityHost == "" {
		s.AuthorityHost = "https://login.microsoftonline.com/"
	}
	var missing []string
	for _, name := range []string{"AZURE_CLIENT_ID", "AZURE_TENANT_ID", "AZURE_FEDERATED_TOKEN_FILE"} {
		if getenv(name) == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return s, fmt.Errorf("%s not set: label the pod azure.workload.identity/use=true and annotate its ServiceAccount with azure.workload.identity/client-id", strings.Join(missing, ", "))
	}
	return s, nil
}

func (s *Source) Cloud() string { return "azure" }

func (s *Source) Kinds() []string { return []string{"scope"} }

func (s *Source) Check(kind string, value any) error {
	if kind != "scope" {
		return errors.New("cloud-auth-azure supports only the scope kind")
	}
	scope, ok := value.(string)
	if !ok || !strings.HasSuffix(scope, "/.default") {
		return fmt.Errorf("%v must be a resource scope ending in /.default", value)
	}
	return nil
}

// Fetch asks Entra ID for a new token every time; nothing is cached.
func (s *Source) Fetch(ctx context.Context, _ string, value any) (plugin.Token, error) {
	assertion, err := os.ReadFile(s.TokenFile)
	if err != nil {
		return plugin.Token{}, fmt.Errorf("read service account token: %w", err)
	}
	form := url.Values{
		"grant_type":            {"client_credentials"},
		"client_id":             {s.ClientID},
		"scope":                 {value.(string)},
		"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"},
		"client_assertion":      {strings.TrimSpace(string(assertion))},
	}
	endpoint := strings.TrimSuffix(s.AuthorityHost, "/") + "/" + url.PathEscape(s.TenantID) + "/oauth2/v2.0/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return plugin.Token{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	start := time.Now()
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return plugin.Token{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return plugin.Token{}, err
	}

	var r struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return plugin.Token{}, fmt.Errorf("entra id: HTTP %d, unreadable body", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK || r.AccessToken == "" {
		if r.Error == "" {
			return plugin.Token{}, fmt.Errorf("entra id: HTTP %d", resp.StatusCode)
		}
		// error_description starts with the AADSTS code and holds no secret.
		return plugin.Token{}, fmt.Errorf("entra id: %s: %s", r.Error, firstLine(r.Description))
	}
	if r.ExpiresIn <= 0 {
		return plugin.Token{}, errors.New("entra id: response has no expires_in")
	}
	return plugin.Token{Value: r.AccessToken, Expiry: start.Add(time.Duration(r.ExpiresIn) * time.Second)}, nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\r\n")
	line, _, _ = strings.Cut(line, "\n")
	return line
}

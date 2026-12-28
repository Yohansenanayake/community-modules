// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

// Package azure gets Microsoft Entra tokens with the pod's workload identity.
package azure

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"

	"github.com/openriti-platform/ecosystem-modules/cloud-auth/internal/core"
)

// Cloud is Azure's core.Cloud.
type Cloud struct {
	transport policy.Transporter // for tests; nil means HTTP
}

func (Cloud) Name() string { return "azure" }

func (Cloud) TokenTypes() []string { return []string{"accessToken"} }

// CheckEnv treats an empty variable as missing, which the SDK doesn't: the
// webhook sets an empty AZURE_CLIENT_ID if the service account has no client ID.
func (Cloud) CheckEnv() error {
	var missing []string
	for _, name := range []string{"AZURE_CLIENT_ID", "AZURE_TENANT_ID", "AZURE_FEDERATED_TOKEN_FILE"} {
		if os.Getenv(name) == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("not set: %s; the workload identity webhook sets them, so check the pod's label "+
		"azure.workload.identity/use and its service account's annotation azure.workload.identity/client-id",
		strings.Join(missing, ", "))
}

func (c Cloud) NewTokenSource(_ string, decode func(v any) error) (core.TokenSource, error) {
	var settings struct {
		Scope string `yaml:"scope"`
	}
	if err := decode(&settings); err != nil {
		return nil, err
	}
	if !strings.HasSuffix(settings.Scope, "/.default") {
		return nil, fmt.Errorf("scope %q must end in /.default", settings.Scope)
	}
	// Core reports missing variables once. Creating the credential would make
	// the SDK report them again, for every token file.
	if c.CheckEnv() != nil {
		return nil, nil
	}
	// One credential per token file: it holds a lock during a request, so with
	// a shared one a hung request would block every file.
	cred, err := azidentity.NewWorkloadIdentityCredential(&azidentity.WorkloadIdentityCredentialOptions{
		ClientOptions: azcore.ClientOptions{Transport: c.transport},
	})
	if err != nil {
		return nil, err
	}
	return &accessToken{cred: cred, scope: settings.Scope}, nil
}

type accessToken struct {
	cred  *azidentity.WorkloadIdentityCredential
	scope string
}

func (a *accessToken) Fetch(ctx context.Context) (core.Token, error) {
	tok, err := a.cred.GetToken(ctx, policy.TokenRequestOptions{Scopes: []string{a.scope}})
	if err != nil {
		return core.Token{}, loggable(err)
	}
	return core.Token{Value: tok.Token, Expiry: tok.ExpiresOn, RefreshOn: tok.RefreshOn}, nil
}

// token matches an access_token field's value, and a JWT anywhere.
var token = regexp.MustCompile(`("access_token"\s*:\s*")[^"]*|eyJ[\w-]+(\.[\w-]*)*`)

// loggable turns the SDK's error into one line. If Entra answered with an
// error, that line is Entra's own message. Tokens are removed as a precaution:
// in the rare case that the SDK can't read a complete token response, its
// error quotes that response.
func loggable(err error) error {
	oneLine := func(s string) string {
		return token.ReplaceAllString(strings.Join(strings.Fields(s), " "), "${1}[token removed]")
	}
	var authErr *azidentity.AuthenticationFailedError
	if errors.As(err, &authErr) && authErr.RawResponse != nil {
		var entra struct {
			Description string `json:"error_description"`
			Codes       []int  `json:"error_codes"`
		}
		body, _ := runtime.Payload(authErr.RawResponse)
		if json.Unmarshal(body, &entra) == nil && len(entra.Codes) > 0 {
			return &core.CloudError{
				Code:    fmt.Sprintf("AADSTS%d", entra.Codes[0]),
				Message: fmt.Sprintf("Entra answered %d: %s", authErr.RawResponse.StatusCode, oneLine(entra.Description)),
			}
		}
	}
	return errors.New(oneLine(err.Error()))
}

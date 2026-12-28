// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"time"
)

// Token is what a cloud returns for one tokenFiles entry.
type Token struct {
	Value     string
	Expiry    time.Time
	RefreshOn time.Time // when the SDK plans to renew it; zero if it doesn't say
}

// Cloud is what each image adds: its token types and how to get them.
type Cloud interface {
	// Name is the cloud's name in the metrics and logs, such as "azure".
	Name() string
	// CheckEnv names what's missing from the env vars that give the pod its
	// identity.
	CheckEnv() error
	// TokenTypes lists the token types the image accepts, such as "accessToken".
	TokenTypes() []string
	// NewTokenSource checks a tokenFiles entry's settings for tokenType and
	// returns what fetches that entry's token. It makes no call to the cloud.
	// decode reads the settings block into a struct whose fields all have yaml
	// tags.
	NewTokenSource(tokenType string, decode func(v any) error) (TokenSource, error)
}

// TokenSource fetches one tokenFiles entry's token. It's asked every minute, so
// it returns the same token until it renews it, well over a minute before
// expiry. Its errors are logged, so they must not hold a token.
type TokenSource interface {
	Fetch(ctx context.Context) (Token, error)
}

// CloudError is a Fetch error with the cloud's own code, such as
// "AADSTS700213", which gets its own log field.
type CloudError struct {
	Code    string
	Message string
}

func (e *CloudError) Error() string { return e.Message }

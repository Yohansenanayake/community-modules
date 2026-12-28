// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeCloud accepts Azure's accessToken, whose scope must end in /.default,
// and AWS's rdsAuthToken.
type fakeCloud struct{}

type fakeTokenSource struct{}

func (fakeCloud) Name() string { return "fake" }

func (fakeCloud) CheckEnv() error { return nil }

func (fakeCloud) TokenTypes() []string { return []string{"accessToken", "rdsAuthToken"} }

func (fakeCloud) NewTokenSource(tokenType string, decode func(any) error) (TokenSource, error) {
	switch tokenType {
	case "accessToken":
		var s struct {
			Scope string `yaml:"scope"`
		}
		if err := decode(&s); err != nil {
			return nil, err
		}
		if !strings.HasSuffix(s.Scope, "/.default") {
			return nil, errors.New("scope must end in /.default")
		}
	case "rdsAuthToken":
		var s struct {
			Host   string `yaml:"host"`
			Port   string `yaml:"port"`
			User   string `yaml:"user"`
			Region string `yaml:"region,omitempty"`
		}
		if err := decode(&s); err != nil {
			return nil, err
		}
	}
	return fakeTokenSource{}, nil
}

func (fakeTokenSource) Fetch(context.Context) (Token, error) { return Token{}, errors.New("not used") }

func writeConfig(t *testing.T, yaml string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cloud-auth.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadObserverExample(t *testing.T) {
	file := writeConfig(t, `
tokenFiles:
  - path: /var/run/cloud-auth/db.pgpass
    accessToken:
      scope: https://ossrdbms-aad.database.windows.net/.default
    template: "*:*:*:*:{{.Token | pgpass}}"
  - path: /var/run/cloud-auth/storage.json
    accessToken:
      scope: https://storage.azure.com/.default
    template: |
      {"account": {{.Vars.STORAGE_ACCOUNT | json}},
       "accessToken": {{.Token | json}},
       "expiresOn": {{.Expiry | json}}}
`)
	cfg, err := Load([]string{
		"CLOUDAUTH_CONFIG_FILE=" + file,
		"CLOUDAUTH_VAR_STORAGE_ACCOUNT=ocobsarchive",
		"CLOUDAUTH_VAR_DSN=postgres://h/db?sslmode=require&a=b", // a value may hold '='
		"CLOUDAUTH_VAR_=ignored",
		"HOME=/home/nonroot",
	}, fakeCloud{})
	if err != nil {
		t.Fatal(err)
	}

	var paths []string
	for _, tf := range cfg.TokenFiles {
		paths = append(paths, tf.Path)
		if tf.Source == nil || tf.template == nil {
			t.Errorf("%s: token source or template not set", tf.Path)
		}
		if scope, _ := tf.Settings["scope"].(string); tf.TokenType != "accessToken" || !strings.HasSuffix(scope, "/.default") {
			t.Errorf("%s: token type %q with settings %v", tf.Path, tf.TokenType, tf.Settings)
		}
	}
	if want := []string{"/var/run/cloud-auth/db.pgpass", "/var/run/cloud-auth/storage.json"}; !slices.Equal(paths, want) {
		t.Errorf("paths = %v, want %v", paths, want)
	}
	if got := cfg.Vars["DSN"]; got != "postgres://h/db?sslmode=require&a=b" {
		t.Errorf("DSN = %q", got)
	}
	if len(cfg.Vars) != 2 {
		t.Errorf("vars = %v, want STORAGE_ACCOUNT and DSN only", cfg.Vars)
	}
	if want := []string{"CLOUDAUTH_VAR_DSN"}; !slices.Equal(cfg.UnusedVars, want) {
		t.Errorf("unused = %v, want %v", cfg.UnusedVars, want)
	}
	if cfg.HealthAddr != ":8686" {
		t.Errorf("health addr = %q, want the default :8686", cfg.HealthAddr)
	}
}

func TestLoadListsEveryProblem(t *testing.T) {
	_, err := parseConfig([]byte(`
tokenFiles:
  - path: relative/db.pgpass
    accessToken: {scope: https://ossrdbms-aad.database.windows.net/.default}
  - path: /run/a//db.pgpass
    accessToken: {scope: https://ossrdbms-aad.database.windows.net}
    template: "{{.Vars.DB_HOST}}:{{.Token}}"
  - path: /run/a/db.pgpass
    accessToken: {scope: https://ossrdbms-aad.database.windows.net/.default}
    rdsAuthToken: {host: db.example}
  - scope: https://ossrdbms-aad.database.windows.net/.default
  - path: /run/b
    accessToken: {scope: https://ossrdbms-aad.database.windows.net/.default}
    template: "*:*:*:*:static"
  - path: /run/c
    accessToken: {scope: https://ossrdbms-aad.database.windows.net/.default}
    template: "{{.Token"
  - path: /run/d
    accessToken: {scpoe: https://ossrdbms-aad.database.windows.net/.default}
  - path: /run/e
    accessToken: https://ossrdbms-aad.database.windows.net/.default
`), map[string]string{}, fakeCloud{})
	if err == nil {
		t.Fatal("want an error")
	}

	want := []string{
		`tokenFiles[0]: path "relative/db.pgpass" must be absolute`,
		`tokenFiles[1]: accessToken: scope must end in /.default`,
		`tokenFiles[1]: template reads .Vars.DB_HOST, but CLOUDAUTH_VAR_DB_HOST is not set`,
		`tokenFiles[2]: path /run/a/db.pgpass is already tokenFiles[1]'s`,
		`tokenFiles[2]: set one token type, not accessToken and rdsAuthToken`,
		`tokenFiles[3]: unknown key "scope"; a token file takes path, template and one of: accessToken, rdsAuthToken`,
		`tokenFiles[3]: path is required`,
		`tokenFiles[4]: template doesn't write the token`,
		`tokenFiles[5]: template: /run/c:1: unclosed action`,
		`tokenFiles[6]: accessToken: unknown key "scpoe"`,
		`tokenFiles[7]: accessToken: must be a block of settings`,
	}
	got := strings.Split(err.Error(), "\n")
	if !slices.Equal(got, want) {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// azureCloud accepts only accessToken, like the Azure image.
type azureCloud struct{ fakeCloud }

func (azureCloud) TokenTypes() []string { return []string{"accessToken"} }

func TestOtherCloudsTokenTypeFails(t *testing.T) {
	const want = `tokenFiles[0]: unknown key "rdsAuthToken"; a token file takes path, template and one of: accessToken`
	tests := map[string]string{
		"alone":                   "tokenFiles:\n  - path: /run/a\n    rdsAuthToken: {host: h}\n",
		"beside a supported type": "tokenFiles:\n  - path: /run/a\n    accessToken: {scope: x/.default}\n    rdsAuthToken: {host: h}\n",
	}
	for name, config := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := parseConfig([]byte(config), nil, azureCloud{})
			if err == nil || err.Error() != want {
				t.Errorf("got %v, want %s", err, want)
			}
		})
	}
}

func TestTemplateMayTransformTheToken(t *testing.T) {
	_, err := parseConfig([]byte(`
tokenFiles:
  - path: /run/basic-auth
    accessToken: {scope: https://example.com/.default}
    template: '{{printf "user:%s" .Token | b64enc}}'
`), nil, fakeCloud{})
	if err != nil {
		t.Errorf("a template that encodes the token must pass: %v", err)
	}
}

func TestLoadRejects(t *testing.T) {
	tests := []struct{ name, config, want string }{
		{"a version field", "version: 1\ntokenFiles: []", "field version not found"},
		{"an empty file", "", "no tokenFiles"},
		{"an empty list", "tokenFiles: []", "no tokenFiles"},
		{"a token file without a type", "tokenFiles:\n  - path: /run/a\n", "no token type; set one of: accessToken, rdsAuthToken"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseConfig([]byte(tt.config), nil, fakeCloud{})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got %v, want an error containing %q", err, tt.want)
			}
		})
	}
}

func TestLoadNeedsTheConfigFile(t *testing.T) {
	if _, err := Load(nil, fakeCloud{}); err == nil || !strings.Contains(err.Error(), "CLOUDAUTH_CONFIG_FILE") {
		t.Errorf("got %v, want an error naming CLOUDAUTH_CONFIG_FILE", err)
	}
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	if _, err := Load([]string{"CLOUDAUTH_CONFIG_FILE=" + missing}, fakeCloud{}); err == nil || !strings.Contains(err.Error(), missing) {
		t.Errorf("got %v, want an error naming %s", err, missing)
	}
}

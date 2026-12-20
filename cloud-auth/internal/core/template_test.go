// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const entraToken = "eyJ0eXAiOiJKV1QifQ.eyJhdWQiOiJvc3NyZGJtcyJ9.c2ln-_A1"

// An RDS IAM token is a presigned URL, so it holds ':'.
const rdsToken = "db.example.eu-west-1.rds.amazonaws.com:5432/?Action=connect&DBUser=oc_observer&X-Amz-Signature=ab12"

var expiry = time.Date(2026, 12, 10, 11, 32, 5, 0, time.UTC)

func mustRender(t *testing.T, text, token string, vars map[string]string) string {
	t.Helper()
	tpl, err := parseTemplate("/run/test", text)
	if err != nil {
		t.Fatalf("parse %q: %v", text, err)
	}
	out, err := render(tpl, Token{Value: token, Expiry: expiry}, vars)
	if err != nil {
		t.Fatalf("render %q: %v", text, err)
	}
	return string(out)
}

func TestDocumentedTemplates(t *testing.T) {
	tests := []struct{ name, template, token, want string }{
		{"no template writes the raw token", "", entraToken, entraToken},
		{"pgx and node-postgres", "*:*:*:*:{{.Token | pgpass}}", entraToken, "*:*:*:*:" + entraToken},
		{"asyncpg", "*:*:*:*:{{.Token}}", entraToken, "*:*:*:*:" + entraToken},
		{"pgx with an RDS token", "*:*:*:*:{{.Token | pgpass}}", rdsToken,
			`*:*:*:*:db.example.eu-west-1.rds.amazonaws.com\:5432/?Action=connect&DBUser=oc_observer&X-Amz-Signature=ab12`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := mustRender(t, tt.template, tt.token, nil); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestPgpassEscapesBackslashBeforeColon(t *testing.T) {
	if got := mustRender(t, "{{.Token | pgpass}}", `a\:b`, nil); got != `a\\\:b` {
		t.Errorf("got %q, want %q", got, `a\\\:b`)
	}
}

func TestJSONTemplate(t *testing.T) {
	const text = `{"account": {{.Vars.STORAGE_ACCOUNT | json}},
 "container": {{.Vars.STORAGE_CONTAINER | json}},
 "accessToken": {{.Token | json}},
 "expiresOn": {{.Expiry | json}}}`
	vars := map[string]string{"STORAGE_ACCOUNT": `oc"obs`, "STORAGE_CONTAINER": "alert-archive"}

	var got map[string]string
	if err := json.Unmarshal([]byte(mustRender(t, text, entraToken, vars)), &got); err != nil {
		t.Fatalf("output isn't JSON: %v", err)
	}
	want := map[string]string{
		"account":     `oc"obs`,
		"container":   "alert-archive",
		"accessToken": entraToken,
		"expiresOn":   "2026-12-10T11:32:05Z",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

func TestExpiryIsRFC3339InUTC(t *testing.T) {
	tpl, _ := parseTemplate("/run/test", "{{.Expiry}}")
	colombo := time.FixedZone("+0530", 5*3600+1800)
	out, err := render(tpl, Token{Value: entraToken, Expiry: time.Date(2026, 12, 10, 17, 2, 5, 0, colombo)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "2026-12-10T11:32:05Z" {
		t.Errorf("got %q", out)
	}
}

func TestFuncs(t *testing.T) {
	tests := []struct {
		name, template string
		vars           map[string]string
		want           string
	}{
		{"default fills an empty value", `{{.Vars.PORT | default "5432"}}`, map[string]string{"PORT": ""}, "5432"},
		{"default keeps a set value", `{{.Vars.PORT | default "5432"}}`, map[string]string{"PORT": "6432"}, "6432"},
		{"b64enc", `{{.Vars.USER | b64enc}}`, map[string]string{"USER": "a:b"}, "YTpi"},
		{"urlquery", `{{.Vars.USER | urlquery}}`, map[string]string{"USER": "sa@proj.iam"}, "sa%40proj.iam"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := mustRender(t, tt.template, entraToken, tt.vars); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMissingValueFailsRender(t *testing.T) {
	tpl, _ := parseTemplate("/run/db.pgpass", "{{.Vars.DB_HOST}}")
	_, err := render(tpl, Token{Value: entraToken, Expiry: expiry}, map[string]string{})
	if err == nil || !strings.Contains(err.Error(), "/run/db.pgpass") || !strings.Contains(err.Error(), "DB_HOST") {
		t.Errorf("got %v, want an error naming the file and DB_HOST", err)
	}
}

// Regression guard: no template function may return an env var or a file's
// content, or a template could copy the pod's credential into a token file.
// Calls every function with env var names and a file path as arguments.
func TestNoFuncReadsEnvOrFiles(t *testing.T) {
	const secret = "cloudauth-test-secret"
	t.Setenv("CLOUDAUTH_TEST_SECRET", secret)
	path := filepath.Join(t.TempDir(), "azure-identity-token")
	if err := os.WriteFile(path, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	probes := []string{"CLOUDAUTH_TEST_SECRET", "$CLOUDAUTH_TEST_SECRET", "${CLOUDAUTH_TEST_SECRET}", path, "file://" + path}

	for name, fn := range funcs {
		f := reflect.ValueOf(fn)
		ft := f.Type()
		for _, probe := range probes {
			args := make([]reflect.Value, ft.NumIn())
			for i := range args {
				in := ft.In(i)
				if ft.IsVariadic() && i == ft.NumIn()-1 {
					in = in.Elem()
				}
				if in.Kind() != reflect.String && in.Kind() != reflect.Interface {
					t.Fatalf("%s takes a %s; extend this test to probe it", name, in)
				}
				args[i] = reflect.ValueOf(probe).Convert(in)
			}
			for _, out := range f.Call(args) {
				if strings.Contains(fmt.Sprint(out.Interface()), secret) {
					t.Errorf("%s(%q) returned the secret", name, probe)
				}
			}
		}
	}
}

func TestTemplateVars(t *testing.T) {
	const text = `{{define "x"}}{{.Vars.D}}{{end}}` +
		`{{.Vars.A | pgpass}}` +
		`{{if .Vars.B}}{{.Vars.A}}{{else}}{{range $k, $v := .Vars}}{{$.Vars.C}}{{end}}{{end}}` +
		`{{template "x" .}}{{.Token}}{{.Vars}}`
	tpl, err := parseTemplate("/run/test", text)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := templateVars(tpl), []string{"A", "B", "C", "D"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

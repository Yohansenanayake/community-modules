// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSource hands out numbered tokens; fail makes Fetch return an error.
type fakeSource struct {
	mu       sync.Mutex
	n        int
	fail     bool
	lifetime time.Duration
}

func (f *fakeSource) Cloud() string { return "fake" }

func (f *fakeSource) Kinds() []string { return []string{"scope", "rds"} }

func (f *fakeSource) Check(kind string, v any) error {
	if s, ok := v.(string); kind != "scope" || !ok || !strings.HasSuffix(s, "/.default") {
		return fmt.Errorf("bad kind %s: %v", kind, v)
	}
	return nil
}

func (f *fakeSource) Fetch(context.Context, string, any) (Token, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return Token{}, errors.New("AADSTS70021: no matching federated identity record")
	}
	f.n++
	return Token{Value: fmt.Sprintf("tok%d", f.n), Expiry: time.Now().Add(f.lifetime)}, nil
}

func TestLoadObserverExample(t *testing.T) {
	cfg, err := Load([]byte(`
tokenFiles:
  - path: /var/run/cloud-auth/db.pgpass
    scope: https://ossrdbms-aad.database.windows.net/.default
    template: "*:*:*:*:{{.Token | pgpass}}"
  - path: /var/run/cloud-auth/storage.json
    scope: https://storage.azure.com/.default
    template: |
      {"account": {{.Vars.STORAGE_ACCOUNT | json}}, "accessToken": {{.Token | json}}, "expiresOn": {{.Expiry | json}}}
  - path: /var/run/cloud-auth/raw.token
    scope: https://redis.azure.com/.default
`), map[string]string{"STORAGE_ACCOUNT": "acct", "TYPO": "x"}, &fakeSource{})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Files) != 3 || cfg.Files[2].Template != nil {
		t.Fatalf("files: %+v", cfg.Files)
	}
	if strings.Join(cfg.Unused, ",") != "TYPO" {
		t.Errorf("unused: %v", cfg.Unused)
	}
}

func TestLoadListsEveryProblem(t *testing.T) {
	_, err := Load([]byte(`
tokenFiles:
  - path: relative/db.pgpass
    scope: https://ossrdbms-aad.database.windows.net/.default
  - path: /run/a//db.pgpass
    scope: https://ossrdbms-aad.database.windows.net
  - path: /run/a/db.pgpass
    scope: https://x/.default
    rds: {host: h}
  - path: /run/b
    scope: https://x/.default
    template: "{{.Vars.MISSING}}:{{.Token}}"
  - path: /run/c
    scope: https://x/.default
    template: "{{.Token"
  - path: /run/d
    scope: https://x/.default
    template: "*:*:*:*:fixed"
  - path: /run/e
    scope: https://x/.default
    templte: "{{.Token}}"
`), map[string]string{}, &fakeSource{})
	if err == nil {
		t.Fatal("want an error")
	}
	for _, want := range []string{
		`tokenFiles[0].path: "relative/db.pgpass" isn't absolute`,
		"tokenFiles[1].scope: bad kind",
		`tokenFiles[2].path: "/run/a/db.pgpass" is also tokenFiles[1].path`,
		"tokenFiles[2]: needs exactly one token kind, got [rds scope]",
		"names .Vars.MISSING, but CLOUDAUTH_VAR_MISSING isn't set",
		"tokenFiles[4].template:",
		"tokenFiles[5].template: doesn't use .Token",
		`tokenFiles[6]: unknown field "templte" (token kinds: scope, rds)`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q:\n%v", want, err)
		}
	}
}

func TestLoadRejectsUnknownTopLevelKey(t *testing.T) {
	for _, data := range []string{
		"version: 1\ntokenFiles: [{path: /a, scope: s/.default}]\n",
		"outputs: [{path: /a, scope: s/.default}]\n",
	} {
		if _, err := Load([]byte(data), nil, &fakeSource{}); err == nil {
			t.Errorf("want an error for %q", data)
		}
	}
}

func TestRender(t *testing.T) {
	exp := time.Date(2026, 12, 10, 11, 32, 5, 0, time.UTC)
	tok := Token{Value: `host:5432/?Action=connect&X=a\b`, Expiry: exp}
	for _, c := range []struct{ tmpl, want string }{
		{"*:*:*:*:{{.Token | pgpass}}", `*:*:*:*:host\:5432/?Action=connect&X=a\\b`},
		{"{{.Expiry | json}}", `"2026-12-10T11:32:05Z"`},
		{`{{.Vars.PORT | default "5432"}}/{{.Vars.EMPTY | default "d"}}`, "6432/d"},
		{"{{.Vars.PORT | b64enc}}", "NjQzMg=="},
		{"{{.Token | urlquery}}", "host%3A5432%2F%3FAction%3Dconnect%26X%3Da%5Cb"},
	} {
		tm, err := Parse("t", c.tmpl)
		if err != nil {
			t.Fatal(err)
		}
		got, err := Render(tm, tok, map[string]string{"PORT": "6432", "EMPTY": ""})
		if err != nil || string(got) != c.want {
			t.Errorf("%s: got %q, %v; want %q", c.tmpl, got, err, c.want)
		}
	}
	if got, _ := Render(nil, tok, nil); string(got) != tok.Value {
		t.Errorf("raw: got %q", got)
	}
}

func TestWriteFileReplacesAtomically(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pgpass")
	for _, data := range []string{"one", "two"} {
		if err := WriteFile(path, []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := os.ReadFile(path)
	info, _ := os.Stat(path)
	entries, _ := os.ReadDir(dir)
	if string(got) != "two" || info.Mode().Perm() != 0o600 || len(entries) != 1 {
		t.Fatalf("content %q, mode %v, %d entries", got, info.Mode().Perm(), len(entries))
	}
}

func TestRefreshDelay(t *testing.T) {
	for lifetime, want := range map[time.Duration]time.Duration{
		60 * time.Minute: 48 * time.Minute, // 20% margin
		15 * time.Minute: 10 * time.Minute, // 5 min margin
		4 * time.Minute:  2 * time.Minute,  // half, never a tight loop
	} {
		if got := refreshDelay(lifetime); got != want {
			t.Errorf("refreshDelay(%v) = %v, want %v", lifetime, got, want)
		}
	}
}

func TestBackoff(t *testing.T) {
	var got []time.Duration
	var d time.Duration
	for i := 0; i < 7; i++ {
		d = nextBackoff(d, false)
		got = append(got, d)
	}
	for i := 0; i < 5; i++ {
		d = nextBackoff(d, true) // the token has expired
		got = append(got, d)
	}
	want := []time.Duration{1, 2, 4, 8, 16, 30, 30, 60, 120, 240, 300, 300}
	for i := range want {
		if got[i] != want[i]*time.Second {
			t.Fatalf("waits %v, want %v (seconds)", got, want)
		}
	}
	for i := 0; i < 1000; i++ {
		if j := jitter(100 * time.Second); j < 80*time.Second || j > 120*time.Second {
			t.Fatalf("jitter(100s) = %v, want within ±20%%", j)
		}
	}
}

func TestRunRefreshesAndKeepsLastGoodFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "db.pgpass")
	src := &fakeSource{lifetime: 300 * time.Millisecond} // refresh every 150 ms
	tm, _ := Parse(path, "*:*:*:*:{{.Token | pgpass}}")
	r := &Runner{
		Config:  &Config{Files: []TokenFile{{Path: path, Kind: "scope", Value: "s/.default", Template: tm}}},
		Source:  src,
		Log:     slog.New(slog.NewJSONHandler(io.Discard, nil)),
		Version: "test",
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- r.Run(ctx, ln) }()

	waitFor(t, func() bool { b, _ := os.ReadFile(path); return string(b) == "*:*:*:*:tok2" })
	if code, body := get(r, "/startupz"); code != 200 {
		t.Errorf("/startupz: %d %s", code, body)
	}
	consecutive := `cloudauth_refresh_consecutive_failures{file="` + path + `"} `
	if _, m := get(r, "/metrics"); !strings.Contains(m, consecutive+"0\n") {
		t.Errorf("metrics lack %q0:\n%s", consecutive, m)
	}

	src.mu.Lock()
	src.fail = true
	src.mu.Unlock()
	waitFor(t, func() bool {
		_, m := get(r, "/metrics")
		failures := `cloudauth_refresh_failures_total{file="` + path + `",stage="token"} `
		return strings.Contains(m, failures) && !strings.Contains(m, failures+"0\n") &&
			strings.Contains(m, consecutive+"1\n")
	})
	if b, _ := os.ReadFile(path); !strings.HasPrefix(string(b), "*:*:*:*:tok") {
		t.Errorf("last good file gone: %q", b)
	}
	_, m := get(r, "/metrics")
	for _, want := range []string{
		`cloudauth_token_expiration_timestamp_seconds{file="` + path + `"}`,
		`cloudauth_last_success_timestamp_seconds{file="` + path + `"}`,
		`cloudauth_refresh_failures_total{file="` + path + `",stage="write"} 0`,
		`cloudauth_info{cloud="fake",version="test"} 1`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("metrics lack %q:\n%s", want, m)
		}
	}
	if code, _ := get(r, "/healthz"); code != 200 {
		t.Errorf("/healthz: %d during failures", code)
	}

	src.mu.Lock()
	src.fail = false
	src.mu.Unlock()
	waitFor(t, func() bool { _, m := get(r, "/metrics"); return strings.Contains(m, consecutive+"0\n") })

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("file removed on exit: %v", err)
	}
}

func TestStartupzWaitsForEveryFile(t *testing.T) {
	r := &Runner{state: map[string]*fileState{"/a": {written: true}, "/b": {}}}
	if code, body := get(r, "/startupz"); code != 503 || !strings.Contains(body, "/b") {
		t.Errorf("/startupz: %d %s", code, body)
	}
}

func TestRunFailsWhenStoppedBeforeWriting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.pgpass")
	r := &Runner{
		Config:  &Config{Files: []TokenFile{{Path: path, Kind: "scope", Value: "s/.default"}}},
		Source:  &fakeSource{fail: true},
		Log:     slog.New(slog.NewJSONHandler(io.Discard, nil)),
		Version: "test",
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // as when the kubelet stops the sidecar after failed startup probes
	if err := r.Run(ctx, ln); err == nil || !strings.Contains(err.Error(), "stopped before writing "+path) {
		t.Fatalf("Run: %v, want an error naming %s", err, path)
	}
}

func get(r *Runner, path string) (int, string) {
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec.Code, rec.Body.String()
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatal("timed out")
}

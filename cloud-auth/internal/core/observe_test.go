// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// scrape returns the samples /metrics serves, without comments.
func scrape(m *metrics) string {
	w := httptest.NewRecorder()
	httpHandler(nil, m).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	var samples []string
	for line := range strings.Lines(w.Body.String()) {
		if !strings.HasPrefix(line, "#") {
			samples = append(samples, line)
		}
	}
	return strings.Join(samples, "")
}

func TestMetrics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		expiry := time.Now().Add(time.Hour)
		sameToken := sourceFunc(func(context.Context) (Token, error) { return Token{Value: "x", Expiry: expiry}, nil })
		ok := tokenFile(t, sameToken)
		noToken := tokenFile(t, sourceFunc(func(context.Context) (Token, error) { return Token{}, errors.New("cloud says no") }))
		noDir := tokenFile(t, sameToken)
		if err := os.Remove(filepath.Dir(noDir.Path)); err != nil {
			t.Fatal(err)
		}
		// Metrics are sorted by path, so give the files short, ordered names.
		names := strings.NewReplacer(ok.Path, "a", noToken.Path, "b", noDir.Path, "c")

		r := start(t, ok, noToken, noDir)
		// The timestamps are Unix seconds. The bubble's clock starts at
		// 2000-01-01T00:00:00Z, 9.466848e+08; the token expires an hour later,
		// 9.466884e+08.
		want := `cloudauth_file_write_failures_total{file="a"} 0
cloudauth_file_write_failures_total{file="b"} 0
cloudauth_file_write_failures_total{file="c"} 1
cloudauth_info{cloud="fake",version="1.2.3"} 1
cloudauth_last_write_timestamp_seconds{file="a"} 9.466848e+08
cloudauth_token_expiration_timestamp_seconds{file="a"} 9.466884e+08
cloudauth_token_fetch_failures_total{file="a"} 0
cloudauth_token_fetch_failures_total{file="b"} 1
cloudauth_token_fetch_failures_total{file="c"} 0
cloudauth_token_fetch_total{file="a"} 1
cloudauth_token_fetch_total{file="b"} 1
cloudauth_token_fetch_total{file="c"} 1
`
		if got := names.Replace(scrape(r.metrics)); got != want {
			t.Errorf("got:\n%s\nwant:\n%s", got, want)
		}

		time.Sleep(fetchInterval)
		synctest.Wait()
		if got := names.Replace(scrape(r.metrics)); !strings.Contains(got, `cloudauth_token_fetch_total{file="a"} 2`) ||
			!strings.Contains(got, `cloudauth_last_write_timestamp_seconds{file="a"} 9.466848e+08`) {
			t.Errorf("a cached answer must count as a fetch and not as a write:\n%s", got)
		}
		_ = r.stop()
	})
}

func logLines(t *testing.T, out string) []map[string]any {
	var lines []map[string]any
	for line := range strings.Lines(out) {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line isn't JSON: %v: %s", err, line)
		}
		lines = append(lines, m)
	}
	return lines
}

func checkFields(t *testing.T, line, want map[string]any) {
	t.Helper()
	for k, v := range want {
		if line[k] != v {
			t.Errorf("%s = %v, want %v, in %v", k, line[k], v, line)
		}
	}
}

func TestRefreshLogs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		begin := time.Now()
		src := &scriptedSource{result: func(n int) (Token, error) {
			if n != 2 {
				return Token{}, &CloudError{Code: "NO1", Message: "cloud says no"}
			}
			time.Sleep(1500 * time.Millisecond)
			return Token{Value: "x", Expiry: begin.Add(time.Hour), RefreshOn: begin.Add(30 * time.Minute)}, nil
		}}
		tf := tokenFile(t, src)
		var out bytes.Buffer
		r := startWithLog(t, slog.NewJSONHandler(&out, nil), &Config{TokenFiles: []TokenFile{tf}})
		time.Sleep(70 * time.Minute)
		_ = r.stop()

		lines := logLines(t, out.String())
		checkFields(t, lines[0], map[string]any{
			"level": "WARN", "msg": "refresh failed", "file": tf.Path, "error": "fetching the token: cloud says no", "errorCode": "NO1",
			"failures": 1.0, "tokenTimeLeft": "unknown",
		})
		if retryIn, err := time.ParseDuration(fmt.Sprint(lines[0]["retryIn"])); err != nil || retryIn > 2*time.Second {
			t.Errorf("retryIn = %v, want about 1s", lines[0]["retryIn"])
		}
		checkFields(t, lines[1], map[string]any{
			"level": "INFO", "msg": "token file written", "file": tf.Path, "fetchTook": "1.5s",
			"expiry": "2000-01-01T01:00:00Z", "refreshOn": "2000-01-01T00:30:00Z",
		})
		checkFields(t, lines[2], map[string]any{"level": "WARN", "failures": 1.0})
		if left, _ := time.ParseDuration(fmt.Sprint(lines[2]["tokenTimeLeft"])); left < 58*time.Minute || left > 59*time.Minute {
			t.Errorf("tokenTimeLeft = %v, want about 59m", lines[2]["tokenTimeLeft"])
		}
		checkFields(t, lines[len(lines)-1], map[string]any{
			"level": "ERROR", "msg": "refresh failed and the token in the file has expired",
		})
	})
}

func TestLogsHoldNoSecrets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "token")
	cfg, err := Load([]string{
		configFileEnv + "=" + writeConfig(t, `
tokenFiles:
  - path: `+path+`
    accessToken: {scope: https://example.com/.default}
    template: '{{.Vars.PASSWORD}}:{{.Token | b64enc}}'
`),
		"CLOUDAUTH_VAR_PASSWORD=secret-used",
		"CLOUDAUTH_VAR_DSN=secret-unused",
	}, stubCloud{src: &scriptedSource{result: func(n int) (Token, error) {
		if n == 1 {
			return Token{}, errors.New("cloud says no")
		}
		return Token{Value: "secret-token", Expiry: time.Now().Add(time.Hour)}, nil
	}}})
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	logConfig(log, "fake", cfg)
	synctest.Test(t, func(t *testing.T) {
		// A failed fetch, a failed write, then a success.
		r := startWithLog(t, log.Handler(), cfg)
		time.Sleep(1300 * time.Millisecond)
		synctest.Wait()
		if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		_ = r.stop()
	})

	for _, want := range []string{
		`"vars":["CLOUDAUTH_VAR_DSN","CLOUDAUTH_VAR_PASSWORD"]`,
		`"tokenType":"accessToken","settings":{"scope":"https://example.com/.default"}`,
		`likely a typo","vars":["CLOUDAUTH_VAR_DSN"]`,
		"fetching the token", "writing the file", "token file written",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %s in the logs:\n%s", want, out.String())
		}
	}
	for _, secret := range []string{"secret", base64.StdEncoding.EncodeToString([]byte("secret-token"))} {
		if strings.Contains(out.String(), secret) {
			t.Errorf("%q reached the logs:\n%s", secret, out.String())
		}
	}
}

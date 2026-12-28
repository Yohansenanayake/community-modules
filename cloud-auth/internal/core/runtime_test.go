// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// scriptedSource answers the nth Fetch (from 1) with result(n) and records
// when each call came.
type scriptedSource struct {
	result func(n int) (Token, error)
	mu     sync.Mutex
	calls  []time.Time
}

func (s *scriptedSource) Fetch(context.Context) (Token, error) {
	s.mu.Lock()
	s.calls = append(s.calls, time.Now())
	n := len(s.calls)
	s.mu.Unlock()
	return s.result(n)
}

func (s *scriptedSource) callTimes() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Time(nil), s.calls...)
}

type sourceFunc func(context.Context) (Token, error)

func (f sourceFunc) Fetch(ctx context.Context) (Token, error) { return f(ctx) }

func tokenFor(lifetime time.Duration) func(int) (Token, error) {
	return func(n int) (Token, error) {
		return Token{Value: "token-" + strconv.Itoa(n), Expiry: time.Now().Add(lifetime)}, nil
	}
}

func tokenFile(t *testing.T, src TokenSource) TokenFile {
	path := filepath.Join(t.TempDir(), "token")
	tmpl, err := parseTemplate(path, "")
	if err != nil {
		t.Fatal(err)
	}
	return TokenFile{Path: path, Source: src, template: tmpl}
}

type running struct {
	metrics         *metrics
	allFilesWritten chan struct{}
	cancel          context.CancelFunc
	done            chan error
}

func newRefresher(log slog.Handler, cfg *Config) *refresher {
	return &refresher{cfg: cfg, log: slog.New(log), metrics: newMetrics("fake", "1.2.3", cfg.TokenFiles)}
}

// start runs files in the bubble; stop cancels and returns run's error.
func start(t *testing.T, files ...TokenFile) *running {
	return startWithLog(t, slog.DiscardHandler, &Config{TokenFiles: files})
}

func startWithLog(t *testing.T, log slog.Handler, cfg *Config) *running {
	ctx, cancel := context.WithCancel(t.Context())
	refresher := newRefresher(log, cfg)
	r := &running{metrics: refresher.metrics, allFilesWritten: make(chan struct{}), cancel: cancel, done: make(chan error, 1)}
	go func() { r.done <- refresher.run(ctx, r.allFilesWritten) }()
	synctest.Wait()
	return r
}

func (r *running) stop() error {
	r.cancel()
	return <-r.done
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

func readFile(t *testing.T, path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestWritesOnlyWhenTheTokenChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		begin := time.Now()
		renewed := begin.Add(12 * time.Hour)
		src := &scriptedSource{result: func(int) (Token, error) {
			if time.Now().Before(renewed) {
				return Token{Value: "token-1", Expiry: begin.Add(24 * time.Hour)}, nil
			}
			return Token{Value: "token-2", Expiry: renewed.Add(24 * time.Hour)}, nil
		}}
		tf := tokenFile(t, src)
		r := start(t, tf)
		if !isClosed(r.allFilesWritten) || readFile(t, tf.Path) != "token-1" {
			t.Fatal("the file must be written at startup")
		}

		// A marker in the file shows whether it gets written again.
		if err := os.WriteFile(tf.Path, []byte("marker"), 0o600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(12*time.Hour - time.Second)
		synctest.Wait()
		if got := readFile(t, tf.Path); got != "marker" {
			t.Errorf("file holds %q: rewritten with an unchanged token", got)
		}
		if n := len(src.callTimes()); n != 12*60 {
			t.Errorf("%d fetches in 12 h, want one a minute", n)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if got := readFile(t, tf.Path); got != "token-2" {
			t.Errorf("file holds %q, want token-2", got)
		}
		if err := r.stop(); err != nil {
			t.Errorf("stop after every file is written: %v, want nil", err)
		}
	})
}

// After a failed write the SDK keeps returning the same cached token, which
// must still reach the file.
func TestFailedWriteIsRetriedWithTheSameToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		expiry := time.Now().Add(time.Hour)
		tf := tokenFile(t, sourceFunc(func(context.Context) (Token, error) {
			return Token{Value: "token-1", Expiry: expiry}, nil
		}))
		dir := filepath.Dir(tf.Path)
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		r := start(t, tf)
		if isClosed(r.allFilesWritten) {
			t.Fatal("a failed write must not count as written")
		}
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if got := readFile(t, tf.Path); got != "token-1" {
			t.Errorf("file holds %q, want token-1", got)
		}
		_ = r.stop()
	})
}

func TestHungFetchTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		tf := tokenFile(t, sourceFunc(func(ctx context.Context) (Token, error) {
			if calls++; calls == 1 {
				<-ctx.Done()
				return Token{}, ctx.Err()
			}
			return tokenFor(time.Hour)(calls)
		}))
		r := start(t, tf)
		time.Sleep(fetchTimeout + 2*time.Second)
		synctest.Wait()
		if !isClosed(r.allFilesWritten) {
			t.Error("a hung fetch must time out and be retried")
		}
		_ = r.stop()
	})
}

// A stop that arrives while the last file is being written still finds every
// file written, so the exit code is 0.
func TestStopDuringTheFirstWrite(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	tf := tokenFile(t, sourceFunc(func(context.Context) (Token, error) {
		cancel()
		return tokenFor(time.Hour)(1)
	}))
	if err := newRefresher(slog.DiscardHandler, &Config{TokenFiles: []TokenFile{tf}}).run(ctx, make(chan struct{})); err != nil {
		t.Errorf("got %v, want nil", err)
	}
	if got := readFile(t, tf.Path); got != "token-1" {
		t.Errorf("file holds %q, want token-1", got)
	}
}

func TestStartupWaitsForEveryFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ok := tokenFile(t, &scriptedSource{result: tokenFor(time.Hour)})
		failing := tokenFile(t, &scriptedSource{result: func(n int) (Token, error) {
			if n < 3 {
				return Token{}, errors.New("cloud says no")
			}
			return tokenFor(time.Hour)(n)
		}})
		r := start(t, ok, failing)
		h := httpHandler(r.allFilesWritten, r.metrics)

		if code := get(h, "/startupz"); code != http.StatusServiceUnavailable {
			t.Errorf("/startupz with a file unwritten: %d, want 503", code)
		}
		if code := get(h, "/healthz"); code != http.StatusOK {
			t.Errorf("/healthz while a refresh fails: %d, want 200", code)
		}
		if _, err := os.Stat(failing.Path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a failed first fetch must leave no file: %v", err)
		}
		time.Sleep(4 * time.Second) // retries after about 1 s and 2 s
		synctest.Wait()
		if code := get(h, "/startupz"); code != http.StatusOK {
			t.Errorf("/startupz once every file is written: %d, want 200", code)
		}
		if err := r.stop(); err != nil {
			t.Errorf("stop: %v, want nil", err)
		}
	})
}

func TestStopBeforeEveryFileIsWritten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		never := &scriptedSource{result: func(int) (Token, error) { return Token{}, errors.New("cloud says no") }}
		r := start(t, tokenFile(t, &scriptedSource{result: tokenFor(time.Hour)}), tokenFile(t, never))
		if err := r.stop(); !errors.Is(err, errFilesNotWritten) {
			t.Errorf("got %v, want errFilesNotWritten, so the exit code is 1", err)
		}
	})
}

func TestFailedRefreshKeepsTheFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := &scriptedSource{result: func(n int) (Token, error) {
			if n == 1 {
				return tokenFor(time.Hour)(n)
			}
			return Token{}, errors.New("cloud says no")
		}}
		tf := tokenFile(t, src)
		begin := time.Now()
		expiry := begin.Add(time.Hour)
		r := start(t, tf)

		time.Sleep(90 * time.Minute)
		synctest.Wait()
		if got := readFile(t, tf.Path); got != "token-1" {
			t.Errorf("file holds %q, want the last good token-1", got)
		}
		calls := src.callTimes()
		if calls[1].Sub(begin) != fetchInterval {
			t.Errorf("second fetch at %v, want %v", calls[1].Sub(begin), fetchInterval)
		}
		for i := 2; i < len(calls); i++ {
			gap := calls[i].Sub(calls[i-1])
			limit := retryCap
			if !calls[i-1].Before(expiry) {
				limit = expiredRetryCap
			}
			if gap > limit*12/10 {
				t.Errorf("retry %d waited %v, over %v plus jitter", i, gap, limit)
			}
			if !calls[i-1].Before(expiry) && gap < limit*8/10 {
				t.Errorf("retry %d after expiry waited %v, want about %v", i, gap, limit)
			}
		}
		_ = r.stop()
	})
}

func TestBackOffStartsOverAfterASuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := &scriptedSource{result: func(n int) (Token, error) {
			if n == 6 {
				return tokenFor(time.Hour)(n)
			}
			return Token{}, errors.New("cloud says no")
		}}
		r := start(t, tokenFile(t, src))
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		calls := src.callTimes()
		if gap := calls[7].Sub(calls[6]); gap > firstRetryWait*12/10 {
			t.Errorf("first retry after a success waited %v, want about %v", gap, firstRetryWait)
		}
		_ = r.stop()
	})
}

func get(h http.Handler, path string) int {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w.Code
}

func TestRefreshRejectsUnusableTokens(t *testing.T) {
	for name, tok := range map[string]Token{
		"empty":   {Value: "", Expiry: time.Now().Add(time.Hour)},
		"expired": {Value: "x", Expiry: time.Now().Add(-time.Second)},
	} {
		t.Run(name, func(t *testing.T) {
			tf := tokenFile(t, &scriptedSource{result: func(int) (Token, error) { return tok, nil }})
			if _, err := newRefresher(slog.DiscardHandler, &Config{TokenFiles: []TokenFile{tf}}).refresh(t.Context(), tf, Token{}); err == nil {
				t.Fatal("want an error")
			}
			if _, err := os.Stat(tf.Path); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("an unusable token must not be written: %v", err)
			}
		})
	}
}

func TestRetryWait(t *testing.T) {
	for _, tt := range []struct {
		failures int
		expired  bool
		want     time.Duration
	}{
		{1, false, time.Second},
		{2, false, 2 * time.Second},
		{6, false, retryCap},
		{100, false, retryCap}, // many failures must not overflow
		{9, true, 256 * time.Second},
		{10, true, expiredRetryCap},
		{100, true, expiredRetryCap},
	} {
		seen := map[time.Duration]bool{}
		for range 100 {
			got := retryWait(tt.failures, tt.expired)
			seen[got] = true
			if got < tt.want*8/10 || got > tt.want*12/10 {
				t.Fatalf("retryWait(%d, %v) = %v, want %v ±20%%", tt.failures, tt.expired, got, tt.want)
			}
		}
		if len(seen) == 1 {
			t.Errorf("retryWait(%d, %v) has no jitter", tt.failures, tt.expired)
		}
	}
}

// stubCloud is fakeCloud with src as every file's token source.
type stubCloud struct {
	fakeCloud
	src TokenSource
}

func (c stubCloud) NewTokenSource(string, func(any) error) (TokenSource, error) { return c.src, nil }

// TestMainExitCodes runs Main for real and stops it with SIGTERM.
func TestMainExitCodes(t *testing.T) {
	t.Run("startup check fails", func(t *testing.T) {
		t.Setenv(configFileEnv, "")
		if code := Main(stubCloud{}); code != 1 {
			t.Errorf("exit code %d, want 1", code)
		}
	})
	for _, tt := range []struct {
		name     string
		src      TokenSource
		startupz int
		want     int
	}{
		{"SIGTERM after every file is written", &scriptedSource{result: tokenFor(time.Hour)}, http.StatusOK, 0},
		{"SIGTERM before", &scriptedSource{result: func(int) (Token, error) { return Token{}, errors.New("cloud says no") }}, http.StatusServiceUnavailable, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			addr := freeAddr(t)
			t.Setenv(healthAddrEnv, addr)
			t.Setenv(configFileEnv, writeConfig(t, "tokenFiles:\n  - path: "+filepath.Join(t.TempDir(), "token")+
				"\n    accessToken: {scope: x}\n"))
			code := make(chan int, 1)
			go func() { code <- Main(stubCloud{src: tt.src}) }()

			waitFor(t, "http://"+addr+"/startupz", tt.startupz)
			if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-code:
				if got != tt.want {
					t.Errorf("exit code %d, want %d", got, tt.want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Main didn't return after SIGTERM")
			}
		})
	}
}

func freeAddr(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// waitFor polls url until it answers with code.
func waitFor(t *testing.T, url string, code int) {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if resp, err := http.Get(url); err == nil {
			resp.Body.Close()
			if resp.StatusCode == code {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s never answered %d", url, code)
}

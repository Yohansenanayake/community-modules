// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	cloudauth "github.com/openriti-platform/ecosystem-modules/cloud-auth"
)

const (
	fetchInterval     = time.Minute
	fetchTimeout      = 30 * time.Second // leaves room for the SDK's own retries
	firstRetryWait    = time.Second
	retryCap          = 30 * time.Second
	expiredRetryCap   = 5 * time.Minute
	retryJitter       = 0.2 // ±20%
	readHeaderTimeout = 5 * time.Second
)

var errFilesNotWritten = errors.New("stopped before every token file was written")

// Main runs the plugin for cloud and returns the exit code: 1 if it stops
// before every token file is written, 0 after.
func Main(cloud Cloud) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg, err := Load(os.Environ(), cloud)
	if err != nil {
		log.Error("startup check failed", "error", err)
		return 1
	}
	logConfig(log, cloud.Name(), cfg)
	ln, err := net.Listen("tcp", cfg.HealthAddr)
	if err != nil {
		log.Error("can't listen on the probe address", "addr", cfg.HealthAddr, "error", err)
		return 1
	}
	r := &refresher{cfg: cfg, log: log, metrics: newMetrics(cloud.Name(), cloudauth.Version, cfg.TokenFiles)}
	allFilesWritten := make(chan struct{})
	srv := &http.Server{Handler: httpHandler(allFilesWritten, r.metrics), ReadHeaderTimeout: readHeaderTimeout}
	go func() {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			log.Error("probe and metrics server stopped", "error", err)
		}
	}()
	defer srv.Close()

	if err := r.run(ctx, allFilesWritten); err != nil {
		log.Error(err.Error())
		return 1
	}
	return 0
}

// logConfig logs what the plugin runs with. Values go by name only, since they
// may come from a Secret.
func logConfig(log *slog.Logger, cloud string, cfg *Config) {
	vars := []string{}
	for _, name := range slices.Sorted(maps.Keys(cfg.Vars)) {
		vars = append(vars, varPrefix+name)
	}
	log.Info("starting", "cloud", cloud, "version", cloudauth.Version, "vars", vars)
	for _, tf := range cfg.TokenFiles {
		log.Info("token file configured", "file", tf.Path, "tokenType", tf.TokenType, "settings", tf.Settings)
	}
	if len(cfg.UnusedVars) > 0 {
		log.Warn("no template reads these values, likely a typo", "vars", cfg.UnusedVars)
	}
}

// httpHandler serves /metrics, /healthz, 200 while the process runs, and
// /startupz, 200 once allFilesWritten is closed.
func httpHandler(allFilesWritten <-chan struct{}, m *metrics) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", m.handler())
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /startupz", func(w http.ResponseWriter, _ *http.Request) {
		select {
		case <-allFilesWritten:
			_, _ = w.Write([]byte("ok\n"))
		default:
			http.Error(w, "token files not written yet", http.StatusServiceUnavailable)
		}
	})
	return mux
}

// refresher keeps the config's token files current.
type refresher struct {
	cfg     *Config
	log     *slog.Logger
	metrics *metrics
}

// run keeps every token file fresh until ctx ends, and closes allFilesWritten
// once each has been written. It returns errFilesNotWritten if ctx ends before
// that.
func (r *refresher) run(ctx context.Context, allFilesWritten chan<- struct{}) error {
	var pending atomic.Int32
	pending.Store(int32(len(r.cfg.TokenFiles)))
	var loops sync.WaitGroup
	for _, tf := range r.cfg.TokenFiles {
		loops.Go(func() {
			r.refreshLoop(ctx, tf, func() {
				if pending.Add(-1) == 0 {
					close(allFilesWritten)
				}
			})
		})
	}
	loops.Wait()
	if pending.Load() > 0 {
		return errFilesNotWritten
	}
	return nil
}

// refreshLoop keeps tf's token current. The cloud's SDK decides when to renew
// a token but only does so when asked, so the loop asks every fetchInterval.
// Failures are retried with back-off and leave the last good file in place.
func (r *refresher) refreshLoop(ctx context.Context, tf TokenFile, onFirstWrite func()) {
	var currentToken Token // the one in the file
	failures := 0
	for {
		wait := fetchInterval
		tok, err := r.refresh(ctx, tf, currentToken)
		switch {
		case err == nil:
			failures = 0
			if currentToken.Value == "" {
				onFirstWrite()
			}
			currentToken = tok
		case ctx.Err() != nil:
			return
		default:
			failures++
			expired := currentToken.Value != "" && !time.Now().Before(currentToken.Expiry)
			wait = retryWait(failures, expired)
			level, msg := slog.LevelWarn, "refresh failed"
			if expired {
				level, msg = slog.LevelError, "refresh failed and the token in the file has expired"
			}
			timeLeft := "unknown"
			if currentToken.Value != "" {
				timeLeft = time.Until(currentToken.Expiry).Round(time.Second).String()
			}
			log := r.log
			if cloudErr := (*CloudError)(nil); errors.As(err, &cloudErr) {
				log = log.With("errorCode", cloudErr.Code)
			}
			log.Log(ctx, level, msg, "file", tf.Path, "error", err, "failures", failures,
				"retryIn", wait.Round(time.Millisecond).String(), "tokenTimeLeft", timeLeft)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// refresh fetches tf's token and writes the file if the token isn't the one
// already written. It returns the token the file now holds.
func (r *refresher) refresh(ctx context.Context, tf TokenFile, currentToken Token) (Token, error) {
	start := time.Now()
	r.metrics.fetches.WithLabelValues(tf.Path).Inc()
	tok, err := fetch(ctx, tf.Source)
	if err != nil {
		r.metrics.fetchFailures.WithLabelValues(tf.Path).Inc()
		return Token{}, fmt.Errorf("fetching the token: %w", err)
	}
	if tok.Value == currentToken.Value {
		return currentToken, nil
	}
	fetchTook := time.Since(start)

	content, err := render(tf.template, tok, r.cfg.Vars)
	if err == nil {
		err = writeFile(tf.Path, content)
	}
	if err != nil {
		r.metrics.writeFailures.WithLabelValues(tf.Path).Inc()
		return Token{}, fmt.Errorf("writing the file: %w", err)
	}
	r.metrics.fileWritten(tf.Path, tok.Expiry)
	log := r.log.With("file", tf.Path, "expiry", tok.Expiry.UTC(), "fetchTook", fetchTook.Round(time.Millisecond).String())
	if !tok.RefreshOn.IsZero() {
		log = log.With("refreshOn", tok.RefreshOn.UTC())
	}
	log.Info("token file written")
	return tok, nil
}

// fetch gets a token from src and rejects one an app couldn't use.
func fetch(ctx context.Context, src TokenSource) (Token, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	tok, err := src.Fetch(ctx)
	switch {
	case err != nil:
		return Token{}, err
	case tok.Value == "":
		return Token{}, errors.New("the cloud returned an empty token")
	case !tok.Expiry.After(time.Now()):
		return Token{}, fmt.Errorf("the cloud returned a token that expired at %s", tok.Expiry.UTC().Format(time.RFC3339))
	}
	return tok, nil
}

// retryWait doubles from 1 s for each failure in a row, up to 30 s, or 5 min
// once the token has expired, with ±20% jitter so pods don't retry in step.
func retryWait(failures int, expired bool) time.Duration {
	limit := retryCap
	if expired {
		limit = expiredRetryCap
	}
	wait := firstRetryWait
	for i := 1; i < failures && wait < limit; i++ {
		wait = min(wait*2, limit)
	}
	spread := 2*rand.Float64() - 1 // random, from -1 to 1
	return time.Duration(float64(wait) * (1 + retryJitter*spread))
}

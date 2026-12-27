// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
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
	ln, err := net.Listen("tcp", cfg.HealthAddr)
	if err != nil {
		log.Error("can't listen on the probe address", "addr", cfg.HealthAddr, "error", err)
		return 1
	}
	allFilesWritten := make(chan struct{})
	srv := &http.Server{Handler: probes(allFilesWritten), ReadHeaderTimeout: readHeaderTimeout}
	go func() {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			log.Error("probe server stopped", "error", err)
		}
	}()
	defer srv.Close()

	if err := run(ctx, cfg, log, allFilesWritten); err != nil {
		log.Error(err.Error())
		return 1
	}
	return 0
}

// probes serves /healthz, 200 while the process runs, and /startupz, 200 once
// allFilesWritten is closed.
func probes(allFilesWritten <-chan struct{}) http.Handler {
	mux := http.NewServeMux()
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

// run keeps every token file fresh until ctx ends, and closes allFilesWritten
// once each has been written. It returns errFilesNotWritten if ctx ends before
// that.
func run(ctx context.Context, cfg *Config, log *slog.Logger, allFilesWritten chan<- struct{}) error {
	var pending atomic.Int32
	pending.Store(int32(len(cfg.TokenFiles)))
	var loops sync.WaitGroup
	for _, tf := range cfg.TokenFiles {
		loops.Go(func() {
			refreshLoop(ctx, tf, cfg.Vars, log, func() {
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
func refreshLoop(ctx context.Context, tf TokenFile, vars map[string]string, log *slog.Logger, onFirstWrite func()) {
	var currentToken Token // the one in the file
	failures := 0
	for {
		wait := fetchInterval
		tok, err := refresh(ctx, tf, vars, currentToken)
		switch {
		case err == nil:
			failures = 0
			if tok.Value != currentToken.Value {
				if currentToken.Value == "" {
					onFirstWrite()
				}
				currentToken = tok
				log.Info("token file written", "file", tf.Path, "expiry", tok.Expiry)
			}
		case ctx.Err() != nil:
			return
		default:
			failures++
			expired := currentToken.Value != "" && !time.Now().Before(currentToken.Expiry)
			wait = retryWait(failures, expired)
			log.Warn("refresh failed", "file", tf.Path, "error", err, "failures", failures, "retryIn", wait)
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
func refresh(ctx context.Context, tf TokenFile, vars map[string]string, currentToken Token) (Token, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	tok, err := tf.Source.Fetch(ctx)
	switch {
	case err != nil:
		return Token{}, fmt.Errorf("token: %w", err)
	case tok.Value == "":
		return Token{}, errors.New("token: the cloud returned an empty token")
	case !tok.Expiry.After(time.Now()):
		return Token{}, fmt.Errorf("token: the cloud returned a token that expired at %s", tok.Expiry.UTC().Format(time.RFC3339))
	case tok.Value == currentToken.Value:
		return currentToken, nil
	}
	content, err := render(tf.template, tok, vars)
	if err == nil {
		err = writeFile(tf.Path, content)
	}
	if err != nil {
		return Token{}, fmt.Errorf("write: %w", err)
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

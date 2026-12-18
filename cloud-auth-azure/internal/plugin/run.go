// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	minMargin         = 5 * time.Minute
	maxBackoff        = 30 * time.Second // while the token is valid, or there's none yet
	maxExpiredBackoff = 5 * time.Minute  // once it has expired
)

// Runner keeps every output's file fresh and serves the probes and metrics.
type Runner struct {
	Config  *Config
	Source  Source
	Log     *slog.Logger
	Version string

	mu    sync.Mutex
	state map[string]*outputState
}

type outputState struct {
	written     bool
	expiry      time.Time
	lastSuccess time.Time
	refreshes   uint64
	failures    map[string]uint64 // by stage: token, write
	consecutive int               // failed attempts since the last success
}

// Run serves on ln and refreshes every output until ctx ends. Files stay on exit.
// It returns an error if ctx ends before every output was written, so the exit
// code shows a sidecar the startupProbe stopped.
func (r *Runner) Run(ctx context.Context, ln net.Listener) error {
	r.state = map[string]*outputState{}
	for _, o := range r.Config.Outputs {
		r.state[o.Path] = &outputState{failures: map[string]uint64{"token": 0, "write": 0}}
		r.Log.Info("output", "output", o.Path, "kind", o.Kind, "value", o.Value, "template", o.Template != nil)
	}
	names := make([]string, 0, len(r.Config.Vars))
	for n := range r.Config.Vars {
		names = append(names, n)
	}
	sort.Strings(names)
	r.Log.Info("starting", "cloud", r.Source.Cloud(), "version", r.Version, "vars", names, "addr", ln.Addr().String())
	if len(r.Config.Unused) > 0 {
		r.Log.Warn("values no template uses; check for typos", "vars", r.Config.Unused)
	}

	srv := &http.Server{Handler: r.Handler(), ReadHeaderTimeout: 5 * time.Second}
	srvErr := make(chan error, 1)
	go func() { srvErr <- srv.Serve(ln) }()

	var wg sync.WaitGroup
	for _, o := range r.Config.Outputs {
		wg.Add(1)
		go func() { defer wg.Done(); r.loop(ctx, o) }()
	}

	var err error
	select {
	case <-ctx.Done():
	case err = <-srvErr:
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	wg.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	if p := r.pending(); err == nil && len(p) > 0 {
		err = fmt.Errorf("stopped before writing %s", strings.Join(p, ", "))
	}
	return err
}

func (r *Runner) loop(ctx context.Context, o Output) {
	retry := 0
	var backoff time.Duration
	expiredLogged := false
	for {
		start := time.Now()
		r.update(o.Path, func(s *outputState) { s.refreshes++ })

		stage := "token"
		tok, err := r.Source.Fetch(ctx, o.Kind, o.Value)
		if err == nil {
			stage = "write"
			var data []byte
			if data, err = Render(o.Template, tok, r.Config.Vars); err == nil {
				err = WriteFile(o.Path, data)
			}
		}
		if ctx.Err() != nil {
			return
		}

		var wait time.Duration
		if err != nil {
			retry++
			var expiry time.Time
			r.update(o.Path, func(s *outputState) { s.failures[stage]++; expiry = s.expiry })
			expired := !expiry.IsZero() && time.Now().After(expiry)
			backoff = nextBackoff(backoff, expired)
			wait = jitter(backoff)
			left := "unknown"
			if !expiry.IsZero() {
				left = time.Until(expiry).Round(time.Second).String()
			}
			r.Log.Warn("refresh failed", "output", o.Path, "stage", stage, "error", err.Error(),
				"retry", retry, "token_time_left", left, "next_retry", wait.String())
			if expired && !expiredLogged {
				expiredLogged = true
				r.Log.Error("token expired without a refresh; new logins fail", "output", o.Path, "expired", expiry)
			}
		} else {
			retry, backoff, expiredLogged = 0, 0, false
			r.update(o.Path, func(s *outputState) { s.written, s.expiry, s.lastSuccess = true, tok.Expiry, time.Now() })
			wait = refreshDelay(tok.Expiry.Sub(start))
			r.Log.Info("refreshed", "output", o.Path, "expiry", tok.Expiry.UTC(),
				"took", time.Since(start).Round(time.Millisecond).String(), "next_refresh", time.Now().Add(wait).UTC())
		}
		r.update(o.Path, func(s *outputState) { s.consecutive = retry })

		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// refreshDelay is the lifetime minus max(5 min, 20%), and at least half the
// lifetime so a short-lived token doesn't refresh in a tight loop.
func refreshDelay(lifetime time.Duration) time.Duration {
	return max(lifetime-max(minMargin, lifetime/5), lifetime/2)
}

// nextBackoff doubles the last wait from 1 s, up to 30 s, or up to 5 min once
// the token has expired: retrying faster then only repeats the error.
func nextBackoff(last time.Duration, expired bool) time.Duration {
	limit := maxBackoff
	if expired {
		limit = maxExpiredBackoff
	}
	return min(max(2*last, time.Second), limit)
}

// jitter spreads d by ±20%, so pods that failed together don't retry in step.
func jitter(d time.Duration) time.Duration {
	return d + time.Duration((rand.Float64()*0.4-0.2)*float64(d))
}

func (r *Runner) update(path string, f func(*outputState)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f(r.state[path])
}

// pending lists the outputs not written yet, sorted.
func (r *Runner) pending() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var p []string
	for path, s := range r.state {
		if !s.written {
			p = append(p, path)
		}
	}
	sort.Strings(p)
	return p
}

// Handler serves /startupz, /healthz and /metrics.
func (r *Runner) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	mux.HandleFunc("/startupz", func(w http.ResponseWriter, _ *http.Request) {
		if p := r.pending(); len(p) > 0 {
			http.Error(w, "not written yet: "+strings.Join(p, ", "), http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("/metrics", r.metrics)
	return mux
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func (r *Runner) metrics(w http.ResponseWriter, _ *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	paths := make([]string, 0, len(r.state))
	for p := range r.state {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	family := func(name, typ, help string, each func(label, path string, s *outputState)) {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
		for _, p := range paths {
			each(`output="`+labelEscaper.Replace(p)+`"`, p, r.state[p])
		}
	}
	family("cloudauth_token_expiration_timestamp_seconds", "gauge", "When the output's current token expires.",
		func(l, _ string, s *outputState) {
			if !s.expiry.IsZero() {
				fmt.Fprintf(w, "cloudauth_token_expiration_timestamp_seconds{%s} %d\n", l, s.expiry.Unix())
			}
		})
	family("cloudauth_last_success_timestamp_seconds", "gauge", "When the output's file was last written.",
		func(l, _ string, s *outputState) {
			if !s.lastSuccess.IsZero() {
				fmt.Fprintf(w, "cloudauth_last_success_timestamp_seconds{%s} %d\n", l, s.lastSuccess.Unix())
			}
		})
	family("cloudauth_refresh_total", "counter", "Refresh attempts.",
		func(l, _ string, s *outputState) { fmt.Fprintf(w, "cloudauth_refresh_total{%s} %d\n", l, s.refreshes) })
	family("cloudauth_refresh_failures_total", "counter", "Failed refreshes by stage: token or write.",
		func(l, _ string, s *outputState) {
			for _, stage := range []string{"token", "write"} {
				fmt.Fprintf(w, "cloudauth_refresh_failures_total{%s,stage=%q} %d\n", l, stage, s.failures[stage])
			}
		})
	family("cloudauth_refresh_consecutive_failures", "gauge", "Failed refreshes since the output's last success.",
		func(l, _ string, s *outputState) {
			fmt.Fprintf(w, "cloudauth_refresh_consecutive_failures{%s} %d\n", l, s.consecutive)
		})
	fmt.Fprintf(w, "# HELP cloudauth_info The plugin's cloud and version.\n# TYPE cloudauth_info gauge\n")
	fmt.Fprintf(w, "cloudauth_info{cloud=\"%s\",version=\"%s\"} 1\n",
		labelEscaper.Replace(r.Source.Cloud()), labelEscaper.Replace(r.Version))
}

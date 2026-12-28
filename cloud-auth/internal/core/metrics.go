// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// metrics cover what the plugin does itself, not what happens inside the
// cloud's SDK. Each vector's only label is the token file's path.
type metrics struct {
	registry        *prometheus.Registry
	tokenExpiration *prometheus.GaugeVec
	lastWrite       *prometheus.GaugeVec
	fetches         *prometheus.CounterVec
	fetchFailures   *prometheus.CounterVec
	writeFailures   *prometheus.CounterVec
}

func newMetrics(cloud, version string, files []TokenFile) *metrics {
	registry := prometheus.NewRegistry()
	factory := promauto.With(registry)
	gauge := func(name, help string) *prometheus.GaugeVec {
		return factory.NewGaugeVec(prometheus.GaugeOpts{Name: name, Help: help}, []string{"file"})
	}
	counter := func(name, help string) *prometheus.CounterVec {
		return factory.NewCounterVec(prometheus.CounterOpts{Name: name, Help: help}, []string{"file"})
	}
	m := &metrics{
		registry:        registry,
		tokenExpiration: gauge("cloudauth_token_expiration_timestamp_seconds", "When the token in the file expires."),
		lastWrite:       gauge("cloudauth_last_write_timestamp_seconds", "When the file was last written."),
		fetches:         counter("cloudauth_token_fetch_total", "Token requests to the cloud's SDK, cached answers included."),
		fetchFailures:   counter("cloudauth_token_fetch_failures_total", "Token requests that failed."),
		writeFailures:   counter("cloudauth_file_write_failures_total", "Failed renders and writes of the file."),
	}
	factory.NewGaugeVec(prometheus.GaugeOpts{Name: "cloudauth_info", Help: "The plugin's cloud and version."},
		[]string{"cloud", "version"}).WithLabelValues(cloud, version).Set(1)

	// Counters start at 0 so an alert sees the first failure as an increase.
	for _, tf := range files {
		for _, c := range []*prometheus.CounterVec{m.fetches, m.fetchFailures, m.writeFailures} {
			c.WithLabelValues(tf.Path)
		}
	}
	return m
}

func (m *metrics) fileWritten(path string, tokenExpiry time.Time) {
	m.tokenExpiration.WithLabelValues(path).Set(float64(tokenExpiry.Unix()))
	m.lastWrite.WithLabelValues(path).SetToCurrentTime()
}

func (m *metrics) handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

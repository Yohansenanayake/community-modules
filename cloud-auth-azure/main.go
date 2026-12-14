// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

// cloud-auth-azure is a sidecar that exchanges the pod's workload identity for
// Entra ID tokens and keeps them in files, each rendered by a template.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/openchoreo/community-modules/cloud-auth-azure/internal/azure"
	"github.com/openchoreo/community-modules/cloud-auth-azure/internal/plugin"
)

var version = "dev" // set with -ldflags "-X main.version=..."

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("exiting", "error", err.Error())
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	src, srcErr := azure.FromEnv(os.Getenv)

	var cfgErr error
	var cfg *plugin.Config
	if path := os.Getenv("CLOUDAUTH_CONFIG_FILE"); path == "" {
		cfgErr = errors.New("CLOUDAUTH_CONFIG_FILE not set")
	} else {
		cfg, cfgErr = plugin.LoadFile(path, plugin.VarsFromEnv(os.Environ()), src)
	}
	if err := errors.Join(srcErr, cfgErr); err != nil {
		return err
	}

	addr := os.Getenv("CLOUDAUTH_HEALTH_ADDR")
	if addr == "" {
		addr = ":8686"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	return (&plugin.Runner{Config: cfg, Source: src, Log: log, Version: version}).Run(ctx, ln)
}

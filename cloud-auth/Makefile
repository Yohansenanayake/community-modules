# Copyright 2026 The OpenChoreo Authors
# SPDX-License-Identifier: Apache-2.0

MODULE_NAME := $(notdir $(CURDIR))

.PHONY: unit-test docker-build

# CI uploads ../<module>-coverage.out to Codecov.
unit-test:
	go test -race -coverprofile=coverage.out ./...
	if [ -f coverage.out ]; then mv coverage.out ../$(MODULE_NAME)-coverage.out; fi

docker-build:
	docker build -t cloud-auth-azure:latest-dev -f Dockerfile.azure .

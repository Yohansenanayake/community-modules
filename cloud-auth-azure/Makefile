# Copyright 2026 The OpenChoreo Authors
# SPDX-License-Identifier: Apache-2.0

MODULE_NAME := $(notdir $(CURDIR))
VERSION := $(shell cat VERSION)
IMAGE ?= ghcr.io/openchoreo/cloud-auth-azure:$(VERSION)

.PHONY: unit-test build docker-build

unit-test:
	go test -race -coverprofile=coverage.out ./...
	mv coverage.out ../$(MODULE_NAME)-coverage.out

build:
	CGO_ENABLED=0 go build -ldflags "-X main.version=$(VERSION)" -o bin/cloud-auth-azure .

docker-build:
	docker build --build-arg VERSION=$(VERSION) -t $(IMAGE) .

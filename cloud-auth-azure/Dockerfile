# Copyright 2026 The OpenChoreo Authors
# SPDX-License-Identifier: Apache-2.0

FROM golang:1.27-alpine AS builder

WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o cloud-auth-azure .

# No shell or package manager: the plugin holds the pod's cloud identity.
# The pod sets runAsUser to the app's UID so the app can read the 0600 files.
FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

COPY --from=builder /app/cloud-auth-azure /cloud-auth-azure
EXPOSE 8686
ENTRYPOINT ["/cloud-auth-azure"]

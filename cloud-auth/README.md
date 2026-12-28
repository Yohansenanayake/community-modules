# Cloud Auth

Cloud Auth is a sidecar that exchanges a pod's workload identity for short-lived cloud tokens. It writes each token into a file, in a format set by a template, and the app reads the file. With it, OpenRiti components such as the observer, the RCA and FinOps agents, and Backstage log in to managed PostgreSQL without passwords.

> **Status:** in development, not released. Azure comes first, as the `cloud-auth-azure` image; AWS and GCP follow.

## Development

```bash
make unit-test
make docker-build # cloud-auth-azure:latest-dev
```

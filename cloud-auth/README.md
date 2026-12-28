# Cloud Auth

Cloud Auth is a sidecar that keeps short-lived cloud tokens in **token files** for the app in its pod. It gets each token with the pod's workload identity, writes it to a token file in the format you choose, and replaces the file when the token is renewed. You don't store a cloud credential in the cluster.

Use it for apps that can load a credential from a file but can't get cloud tokens themselves.

> **Status:** in development, not released.

To add the sidecar to a pod, follow the guide for your cloud:

| Cloud | Image | Guide |
|---|---|---|
| Azure | `cloud-auth-azure` | [azure/README.md](azure/README.md) |

AWS and GCP are planned.

## Use case: passwordless OpenRiti deployments

OpenRiti's observer, RCA agent, FinOps agent and Backstage can use Cloud Auth to log in to a managed PostgreSQL server with tokens instead of passwords. Each has a Helm values overlay that adds the sidecar. To set it up, follow the guide for your cloud:

- [OpenRiti on Azure](azure/README.md#passwordless-openriti-components)

## How it works

- **It starts before the app.** It's a native sidecar (an init container with `restartPolicy: Always`), which needs Kubernetes 1.29 or later. With the startup probe from the guides, the app's container starts once every token file is written.
- **It keeps the token files current.** Every minute it asks the cloud's SDK for each token, and rewrites the token file when the SDK has renewed it. Each file is replaced in one step, so a reader never sees half a file.
- **If a renewal fails,** the last good file stays, and the sidecar keeps trying.
- **It uses the pod's identity.** All tokens in a pod are for the cloud identity of the pod's service account.
- **It runs as the app's user.** Only the user that writes a token file can read it (mode `0600`). Set `runAsUser` on the pod, and the sidecar and the app both get it. If only the app's container or image sets the user, give the sidecar the same `runAsUser`.

## What your app must do

Read the token file each time it needs a token. The sidecar only writes the file: it doesn't notify or restart the app, and a token that the app read once at startup expires.

## Configuration

A config file lists the token files to write:

```yaml
tokenFiles:
  - path: /var/run/cloud-auth/token
    accessToken: # the token type, here one of Azure's
      scope: https://storage.azure.com/.default
  - path: /var/run/cloud-auth/storage.json
    accessToken:
      scope: https://storage.azure.com/.default
    template: |
      {"account": {{.Vars.STORAGE_ACCOUNT | json}}, "token": {{.Token | json}}, "expiresOn": {{.Expiry | json}}}
```

| Key | What it is |
|---|---|
| `path` | The file to write: an absolute path, different for each entry. Use a memory volume. |
| The token type, such as `accessToken` | Which token to get. Set exactly one; your cloud's guide lists the types and their settings. |
| `template` | The file's content. Optional; without it the file holds only the token. |

The sidecar reads the config once, when it starts. If something is wrong, it exits with one error that lists every problem.

### Templates

Templates are Go [`text/template`](https://pkg.go.dev/text/template)s. They can't read environment variables or files.

- **Data:** `.Token`, `.Expiry` (RFC 3339, UTC) and `.Vars.NAME`.
- **Functions:** Go's own, plus `json`, `b64enc`, `default` (`{{.Vars.PORT | default "5432"}}`) and `pgpass`, which escapes `\` and `:` for a PostgreSQL password file.

### Environment variables

| Variable | What it does |
|---|---|
| `CLOUDAUTH_CONFIG_FILE` | The config file's path. Required. |
| `CLOUDAUTH_VAR_<NAME>` | A value for templates, read as `{{.Vars.NAME}}`. |
| `CLOUDAUTH_HEALTH_ADDR` | Where the probes and metrics are served. Default `:8686`. |

## Monitoring

| Endpoint | Answers |
|---|---|
| `/startupz` | 200 once every token file is written |
| `/healthz` | 200 while the process runs, even if renewals fail, since a restart wouldn't help |
| `/metrics` | The metrics below |

| Metric | Meaning |
|---|---|
| `cloudauth_token_expiration_timestamp_seconds` | When the token in the file expires |
| `cloudauth_last_write_timestamp_seconds` | When the file was last written |
| `cloudauth_token_fetch_total` | Times the sidecar asked the SDK for the token, cached answers included |
| `cloudauth_token_fetch_failures_total` | How many of those failed |
| `cloudauth_file_write_failures_total` | Failed writes |
| `cloudauth_info` | Always 1, with the labels `cloud` and `version` |

All but `cloudauth_info` have a `file` label with the file's path. Logs are JSON, and never hold a token or a rendered file.

With the Prometheus Operator, this scrapes every pod whose sidecar names its port `cloud-auth`, as the guides do:

```yaml
apiVersion: monitoring.coreos.com/v1
kind: PodMonitor
metadata:
  name: cloud-auth
  namespace: <namespace>
  labels:
    release: observability-metrics-prometheus # for OpenRiti's Prometheus module; otherwise the label your Prometheus selects
spec:
  namespaceSelector:
    matchNames: [<namespace>]
  selector: {}
  podMetricsEndpoints:
    - port: cloud-auth
```

What to alert on depends on how long your cloud's tokens last, so each guide has its own rules: [Azure](azure/README.md#alerts).

## Troubleshooting

| Symptom | Likely cause |
|---|---|
| The pod stays in `Init` and the sidecar restarts | The config is wrong, or the sidecar can't get its first token. `kubectl describe pod` shows its last log lines. |
| The app can't read a token file | The sidecar runs as a different user. Give it the app's `runAsUser`. |
| The app works at first, and later its token is refused | It read the file only once, or renewals fail. Check the sidecar's log. |

For the cloud's own errors, see your cloud's guide: [Azure](azure/README.md#troubleshooting).

## Development

```bash
make unit-test
make docker-build # cloud-auth-azure:latest-dev
```

`VERSION` and the image tag in the overlays change together; a unit test checks it.

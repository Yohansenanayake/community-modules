# Cloud Auth

Cloud Auth is a sidecar that gets short-lived cloud tokens and writes them to files for your app to read. These files are called **token files**.

It gets the tokens with the pod's workload identity, so you don't store a cloud credential in the cluster. You choose the format of each token file, and Cloud Auth updates the file whenever its token is renewed.

Use it for apps that can read a credential from a file but can't get cloud tokens themselves.

## Get started

To add Cloud Auth to a pod, follow the guide for your cloud:

| Cloud | Image | Guide |
|---|---|---|
| Azure | `cloud-auth-azure` | [azure/README.md](azure/README.md) |

AWS and GCP are planned.

### Passwordless OpenRiti deployments

OpenRiti's observer, RCA agent, FinOps agent and Backstage can use Cloud Auth to log in to a managed PostgreSQL server with tokens instead of passwords. Each cloud's guide has a section for this, with ready-made Helm values for each component:

- [OpenRiti on Azure](azure/README.md#passwordless-openriti-components)

## How it works

Cloud Auth is a native sidecar, which means an init container with `restartPolicy: Always`. It needs Kubernetes 1.29 or later. With the startup probe from the guides, your app starts only after every token file is written.

Every minute, Cloud Auth asks the cloud's SDK for each token. When the SDK has renewed a token, Cloud Auth replaces the token file in one step, so your app never reads a half-written file. If a renewal fails, the last good file stays in place and Cloud Auth keeps trying.

All tokens in a pod are for the same cloud identity, the one linked to the pod's service account.

Only the user that writes a token file can read it (mode `0600`), so the sidecar must run as the same user as your app. The simplest way is to set `runAsUser` on the pod. If only the app's container or image sets the user, set the same `runAsUser` on the sidecar.

## What your app must do

Your app must read the token file each time it needs a token. Cloud Auth only writes the file and doesn't notify or restart the app, so a token that the app reads once at startup will expire.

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

Templates are Go [`text/template`](https://pkg.go.dev/text/template)s. A template can use `.Token`, `.Expiry` (RFC 3339, UTC) and `.Vars.NAME`, which is the value of the environment variable `CLOUDAUTH_VAR_NAME`. It can't read other environment variables or files.

Besides Go's built-in functions, you can use these:

| Function | What it does | Example |
|---|---|---|
| `json` | Writes the value as JSON, with quotes and escaping | `{{.Token \| json}}` |
| `b64enc` | Encodes the value in base64 | `{{.Token \| b64enc}}` |
| `pgpass` | Escapes `\` and `:` for a PostgreSQL password file | `{{.Token \| pgpass}}` |
| `default` | Replaces an empty value. The variable must still be set. | `{{.Vars.PORT \| default "5432"}}` |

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

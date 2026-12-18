# Cloud Auth Plugin for Azure

[![Codecov](https://codecov.io/gh/openchoreo/community-modules/branch/main/graph/badge.svg?flag=cloud-auth-azure)](https://app.codecov.io/gh/openchoreo/community-modules?flags%5B0%5D=cloud-auth-azure)

`cloud-auth-azure` is a sidecar that exchanges a pod's Azure Workload Identity for
short-lived Entra ID tokens and writes them into files, each in a format set by a
template. The app reads the files. First use: the observer, the RCA and FinOps
agents, and Backstage log in to Azure Database for PostgreSQL without passwords,
through a `pgpass` file.

> **Status: proof of concept.** It needs OpenChoreo charts with the `extraFiles`,
> `initContainers`, `extraVolumes`, `extraVolumeMounts`, `podLabels` and
> `podAnnotations` settings on each component, which aren't released yet.

## How it works

- **One instance per pod**, a native sidecar (`initContainers` with
  `restartPolicy: Always`, Kubernetes 1.29+). Its startup probe passes once every
  token file is written, so the app starts after them.
- **Each token file** gets its own token from Entra ID for its scope, renders its
  template and is replaced atomically: memory `emptyDir`, mode `0600`, owned
  by the app's UID.
- **Refresh** happens at expiry minus max(5 min, 20% of the lifetime), with a new
  token each time. A failed refresh keeps the last good file and retries; open
  connections are unaffected. The wait doubles from 1 s up to 30 s while the
  token is valid or there's none yet, and up to 5 min once the token has
  expired. Each wait varies by ±20%, so pods that failed together don't retry in
  step.
- **One identity per workload:** the pod's ServiceAccount maps to one managed
  identity, which the plugin and the app share.

## Install

Each component has a values overlay in [`overlays/`](overlays):

| Component | Chart | Overlay | Reads the file through |
|---|---|---|---|
| Observer | `openchoreo-observability-plane` | `observer.yaml` | `passfile=/var/run/cloud-auth/db.pgpass` in each DSN |
| RCA agent | `openchoreo-observability-plane` | `rca-agent.yaml` | `PGPASSFILE` |
| FinOps agent | `openchoreo-observability-plane` | `finops-agent.yaml` | `PGPASSFILE` |
| Backstage | `openchoreo-control-plane` | `backstage.yaml` | `PGPASSFILE` |

1. Create a user-assigned managed identity per component, with a federated
   credential for the component's ServiceAccount, and map it to a Postgres role.
2. Add the overlay and the identity's client ID:

   ```bash
   helm upgrade openchoreo-observability-plane <chart> --reuse-values \
     -f overlays/observer.yaml \
     --set-string 'observer.serviceAccount.annotations.azure\.workload\.identity/client-id=<client-id>'
   ```

3. Remove the password from the component's DSN or Secret, and leave
   `PGPASSWORD` unset: a configured password beats the file.

Helm replaces lists rather than merging them, so an overlay's `initContainers`,
`extraVolumes`, `extraVolumeMounts` and `extraEnvs` replace yours. Merge them by
hand if you set them already.

`azure.workload.identity/skip-containers` is opt-in. Add it only for an app that
doesn't use its identity itself (Backstage, or an observer without
`oauthClientAssertionFile`): the agents use theirs for Azure OpenAI.

## Configuration

Environment variables:

| Variable | Required | What it does |
|---|---|---|
| `AZURE_CLIENT_ID`, `AZURE_TENANT_ID`, `AZURE_FEDERATED_TOKEN_FILE`, `AZURE_AUTHORITY_HOST` | Set by the workload identity webhook | The pod's identity |
| `CLOUDAUTH_CONFIG_FILE` | Yes | The config file's path |
| `CLOUDAUTH_VAR_<NAME>` | As templates need | A value, read as `{{.Vars.NAME}}`; plain or from a `secretKeyRef` |
| `CLOUDAUTH_HEALTH_ADDR` | No, default `:8686` | The probes' and metrics' address |

The config file, delivered through the chart's `extraFiles`:

```yaml
tokenFiles:
  - path: /var/run/cloud-auth/db.pgpass                       # required, absolute, unique
    scope: https://ossrdbms-aad.database.windows.net/.default # one resource's /.default scope
    template: "*:*:*:*:{{.Token | pgpass}}"                   # optional; unset writes the raw token
```

Templates are Go `text/template` with `missingkey=error`. Data: `.Token`,
`.Expiry` (RFC 3339) and `.Vars.NAME`. Functions: `pgpass` (escapes `\` and `:`),
`json`, `b64enc`, `urlquery` and `default` (`{{.Vars.PORT | default "5432"}}`).
No function reads env vars or files.

| App (driver) | `template` |
|---|---|
| Observer (pgx), Backstage (node-postgres) | `*:*:*:*:{{.Token \| pgpass}}` |
| RCA and FinOps agents (asyncpg) | `*:*:*:*:{{.Token}}` |

asyncpg keeps the `\` of an escape ([MagicStack/asyncpg#1249](https://github.com/MagicStack/asyncpg/issues/1249));
Entra tokens contain neither `:` nor `\`, so the agents' template needs none.

At startup the plugin checks the config and exits with one error listing every
problem: an unknown key (a typo, a token kind other than `scope`, or `version` or
`outputs` from an older file), a relative or repeated path, a scope without
`/.default`, a template that doesn't parse or doesn't use `.Token`, a
`{{.Vars.NAME}}` without its `CLOUDAUTH_VAR_NAME`, and missing `AZURE_*` variables.
A value no template uses logs a warning.

## Runtime

- `/startupz`: 200 once every token file is written. Use it as the startupProbe.
  Stopped before then, the plugin exits 1; stopped after, it exits 0. The
  overlays set `terminationMessagePolicy: FallbackToLogsOnError`, so
  `kubectl describe pod` shows its last log lines, such as the AADSTS error.
- `/healthz`: 200 while the process runs, even when refreshes fail. Use it as the
  livenessProbe. There's no readinessProbe: a failed refresh usually hits every
  replica at once.
- `/metrics`, labelled by `file` (the token file's path):
  `cloudauth_token_expiration_timestamp_seconds`,
  `cloudauth_last_success_timestamp_seconds`, `cloudauth_refresh_total`,
  `cloudauth_refresh_failures_total{stage="token"|"write"}`,
  `cloudauth_refresh_consecutive_failures` (failed refreshes since the last
  success, 0 after one), and `cloudauth_info{cloud, version}`.
- Logs are JSON on stdout, and never hold a token or a rendered file. Values are
  logged by name only.

## Alerts

None ship with the module. These example Prometheus rules are sized to Azure's
24-hour managed identity tokens: a refresh starts 4 h 48 min before expiry.

```yaml
groups:
  - name: cloud-auth
    rules:
      - alert: CloudAuthRefreshFailing
        expr: cloudauth_refresh_consecutive_failures > 0
        for: 10m
        labels: { severity: warning }
        annotations:
          summary: "{{ $labels.pod }} can't refresh {{ $labels.file }}; the current token works until it expires"
      - alert: CloudAuthTokenExpired
        expr: time() > cloudauth_token_expiration_timestamp_seconds
        labels: { severity: critical }
        annotations:
          summary: "{{ $labels.pod }}'s token for {{ $labels.file }} has expired; new logins fail"
      - alert: CloudAuthSidecarRestarting
        expr: increase(kube_pod_init_container_status_restarts_total{container="cloud-auth"}[15m]) > 2
        labels: { severity: warning }
        annotations:
          summary: "{{ $labels.pod }}'s cloud-auth sidecar keeps restarting, so its app doesn't start"
```

- **Refresh failing** waits 10 minutes, well inside the margin, so one transient
  error clears at the next success and doesn't fire.
- **Token expired:** Alertmanager can inhibit the warning while this one fires
  for the same pod and file.
- **Sidecar restarting** covers a pod that never got a token: its timestamp
  gauges don't exist yet, and its other series reset at every restart. It needs
  `kube_pod_init_container_status_restarts_total` in kube-state-metrics'
  `metricAllowlist`, which the `observability-metrics-prometheus` module sets.

## Troubleshooting

| Log | Cause |
|---|---|
| `AZURE_CLIENT_ID ... not set` | The pod lacks the `azure.workload.identity/use: "true"` label, or `skip-containers` names `cloud-auth` |
| `AADSTS70021` | No federated credential matches the ServiceAccount; new ones take a minute or two to apply |
| `AADSTS70025` | The identity has no federated credentials at all, for example after the only one was deleted |
| `AADSTS700016` | The client ID doesn't exist in the tenant |
| The app logs `password authentication failed` | The Postgres role isn't mapped to this identity, or a configured password is used instead of the file |

## Failure modes

When Entra ID refuses tokens (a deleted or wrong federated credential, an Entra
outage):

- **Running pods keep working** until their tokens expire, since each keeps its
  last good file. Managed identity tokens last 24 hours and the refresh starts
  4 h 48 min before expiry, so that's how long a fix has once refreshes fail. In
  testing, Azure Database for PostgreSQL still accepted an expired token for
  about 5 minutes.
- **A new pod never starts:** its first exchange fails, `/startupz` stays 503
  and the app container waits. That happens when a node is drained or upgraded,
  a pod is evicted, a node is lost, or a deployment scales up. A rollout is
  safe: with `RollingUpdate`, Kubernetes keeps the old pod and the rollout
  stalls.
- **Tokens can't be revoked.** To cut a workload off before its token expires,
  drop its Postgres role or set `NOLOGIN`.

To ride out node upgrades during an outage, run two replicas with a
PodDisruptionBudget of `maxUnavailable: 1`: the first evicted pod's replacement
never gets ready, so the second eviction is refused. That costs a replica, and
node upgrades stall until their drain timeout. Backstage's chart has a
`podDisruptionBudget` setting; the observer's and the agents' don't yet.

## Development

```bash
make unit-test
make docker-build IMAGE=<registry>/cloud-auth-azure:dev
```

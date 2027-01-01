# Cloud Auth on Azure

The `cloud-auth-azure` image gets Microsoft Entra access tokens with [Microsoft Entra Workload ID](https://learn.microsoft.com/azure/aks/workload-identity-overview). The [main README](../README.md) covers how the sidecar works, its config file and its metrics.

First [create an identity](#create-an-identity). Then follow one of these:

- [Add the sidecar to a workload](#add-the-sidecar-to-a-workload), for any app
- [Passwordless OpenRiti components](#passwordless-openriti-components), with Helm values for each component

## Create an identity

You need AKS with Kubernetes 1.29 or later, and [its OIDC issuer and workload identity turned on](https://learn.microsoft.com/azure/aks/workload-identity-deploy-cluster).

Create a managed identity for each workload, and let the workload's service account use it:

```bash
az identity create --name <identity> --resource-group <group>
az identity federated-credential create --name <workload> --identity-name <identity> --resource-group <group> \
  --issuer "$(az aks show --name <cluster> --resource-group <group> --query oidcIssuerProfile.issuerUrl --output tsv)" \
  --subject system:serviceaccount:<namespace>:<service account> \
  --audiences api://AzureADTokenExchange
```

The first command prints the identity's `clientId` and `principalId`. The steps below use both.

## Add the sidecar to a workload

This example writes a token for Azure Storage to `/var/run/cloud-auth/token`.

1. Give the identity access to what the app uses:

   ```bash
   az role assignment create --assignee-object-id <principal ID> --assignee-principal-type ServicePrincipal \
     --role "Storage Blob Data Reader" --scope <storage account's resource ID>
   ```

2. Add the sidecar to the pod. The pod needs the label `azure.workload.identity/use: "true"`, so that Azure's workload identity webhook sets up the identity in the pod. The service account needs the identity's client ID. The sidecar needs a config file, and a memory volume that it shares with the app:

   ```yaml
   apiVersion: v1
   kind: ServiceAccount
   metadata:
     name: my-app
     annotations:
       azure.workload.identity/client-id: <client ID>
   ---
   apiVersion: v1
   kind: ConfigMap
   metadata:
     name: my-app-cloud-auth
   data:
     config.yaml: |
       tokenFiles:
         - path: /var/run/cloud-auth/token
           accessToken:
             scope: https://storage.azure.com/.default
   ---
   apiVersion: apps/v1
   kind: Deployment
   metadata:
     name: my-app
   spec:
     selector:
       matchLabels: { app: my-app }
     template:
       metadata:
         labels:
           app: my-app
           azure.workload.identity/use: "true"
       spec:
         serviceAccountName: my-app
         securityContext:
           runAsUser: 1000 # your app's user; the sidecar runs as it too
           runAsNonRoot: true
         initContainers:
           - name: cloud-auth
             image: cr.openriti.dev/openriti-platform/cloud-auth-azure:<version>
             restartPolicy: Always # a sidecar: the app starts once /startupz passes
             env:
               - { name: CLOUDAUTH_CONFIG_FILE, value: /etc/cloud-auth/config.yaml }
             ports:
               - { name: cloud-auth, containerPort: 8686 }
             startupProbe:
               httpGet: { path: /startupz, port: cloud-auth }
               periodSeconds: 2
               failureThreshold: 30
             livenessProbe:
               httpGet: { path: /healthz, port: cloud-auth }
             terminationMessagePolicy: FallbackToLogsOnError
             resources:
               requests: { cpu: 10m, memory: 16Mi }
               limits: { cpu: 100m, memory: 64Mi }
             securityContext:
               allowPrivilegeEscalation: false
               readOnlyRootFilesystem: true
               capabilities: { drop: [ALL] }
               seccompProfile: { type: RuntimeDefault }
             volumeMounts:
               - { name: cloud-auth, mountPath: /var/run/cloud-auth }
               - { name: cloud-auth-config, mountPath: /etc/cloud-auth, readOnly: true }
         containers:
           - name: my-app
             image: <your app>
             volumeMounts:
               - { name: cloud-auth, mountPath: /var/run/cloud-auth, readOnly: true }
         volumes:
           - { name: cloud-auth, emptyDir: { medium: Memory, sizeLimit: 1Mi } }
           - { name: cloud-auth-config, configMap: { name: my-app-cloud-auth } }
   ```

3. Check that the sidecar's log shows `token file written`:

   ```bash
   kubectl logs <pod> --container cloud-auth --namespace <namespace>
   ```

In production, pin the image by its digest.

### Token type

Azure has one token type, `accessToken`. Its only setting is `scope`: the resource the token is for, followed by `/.default`.

| Resource | `scope` |
|---|---|
| Azure Storage | `https://storage.azure.com/.default` |
| Azure Key Vault | `https://vault.azure.net/.default` |
| Azure Database for PostgreSQL or MySQL | `https://ossrdbms-aad.database.windows.net/.default` |
| Your own API | `api://<application ID>/.default` |

### Keep the identity away from the app

The app's container gets the pod's identity too, and could request any token that identity allows. If the app only needs the token files, add this annotation to the pod:

```yaml
azure.workload.identity/skip-containers: my-app # the app's container
```

## Passwordless OpenRiti components

These OpenRiti components can log in to Azure Database for PostgreSQL with a token instead of a password. Each has a Helm values overlay in [`overlays`](overlays) that adds the sidecar and its config.

| Component | Chart | Overlay | Service account |
|---|---|---|---|
| Observer | `openriti-observability-plane` | `observer.yaml` | `observer` |
| RCA agent | `openriti-observability-plane` | `rca-agent.yaml` | `rca-agent` |
| FinOps agent | `openriti-observability-plane` | `finops-agent.yaml` | `finops-agent` |
| Backstage | `openriti-control-plane` | `backstage.yaml` | `openriti-backstage` |

You also need:

- An Azure Database for PostgreSQL flexible server with Microsoft Entra authentication turned on.
- OpenRiti 1.4.0 or later. Older charts don't have the settings that the overlays use.

The steps below are for one component. Repeat them for each.

1. [Create an identity](#create-an-identity) for the component's service account in the table above.

2. Map the identity to a PostgreSQL role, using the identity's principal ID. Connect to the `postgres` database as the server's Entra administrator, and run one of these:

   ```sql
   -- An existing role, which keeps its tables and grants.
   SECURITY LABEL FOR "pgaadauth" ON ROLE "<role>" IS 'aadauth,oid=<principal ID>,type=service';

   -- Or a new role, which then needs its own grants.
   SELECT * FROM pgaadauth_create_principal_with_oid('<role>', '<principal ID>', 'service', false, false);
   ```

   Azure refuses an existing role's password while the role is mapped to an managed identity. If a component still logs in with that password, map the role only when you switch the component to tokens. To use the password again, remove the mapping with `SECURITY LABEL FOR "pgaadauth" ON ROLE "<role>" IS NULL`.

   Backstage creates a database for each of its plugins, so its role also needs `CREATEDB`.

3. Remove the password from the component's Secret, and leave `PGPASSWORD` unset. The component ignores the token file if it finds a password.

   | Component | In the Secret |
   |---|---|
   | Observer | `ALERT_STORE_DSN`: `postgres://<role>@<server>:5432/<database>?sslmode=require&passfile=/var/run/cloud-auth/db.pgpass`<br>The same for `DELIVERY_INSIGHTS_STORE_DSN`, if you set it |
   | RCA and FinOps agents | `SQL_BACKEND_URI`: `postgresql+asyncpg://<role>@<server>:5432/<database>?ssl=require` |
   | Backstage | `postgres-host`, `postgres-port`, `postgres-user` and `postgres-db`, without `postgres-password` |

4. Turn on PostgreSQL and add the identity's client ID in your values.

   If the component uses SQLite now, back up any alerts or reports you want to keep. The upgrade **deletes the SQLite volume**, and the component starts with an empty PostgreSQL database.

   Observer:

   ```yaml
   observer:
     alertStoreBackend: postgresql
     serviceAccount:
       annotations:
         azure.workload.identity/client-id: <client ID>
   ```

   RCA agent:

   ```yaml
   rca:
     reportBackend: postgresql
     serviceAccount:
       annotations:
         azure.workload.identity/client-id: <client ID>
   ```

   FinOps agent:

   ```yaml
   finOpsAgent:
     reportBackend: postgresql
     serviceAccount:
       annotations:
         azure.workload.identity/client-id: <client ID>
   ```

   Backstage:

   ```yaml
   backstage:
     database:
       type: postgresql
       postgresql:
         ssl: true
     serviceAccount:
       annotations:
         azure.workload.identity/client-id: <client ID>
   ```

5. Upgrade the chart, with the overlay before your own values:

   ```bash
   helm upgrade <release> <chart> --namespace <namespace> \
     --values overlays/observer.yaml --values my-values.yaml
   ```

   Helm replaces lists instead of merging them. If your values already set `initContainers`, `extraVolumes`, `extraVolumeMounts`, or `extraEnvs` (`extraEnv` for Backstage), copy the overlay's entries into your lists.

6. Check that the sidecar's log shows `token file written`:

   ```bash
   kubectl logs <pod> --container cloud-auth --namespace <namespace>
   ```

   If the component can't log in, the error in its log shows why:

   | Error | Likely cause |
   |---|---|
   | `password authentication failed` | The role isn't mapped to this identity |
   | `The access token has invalid format` | The role is mapped, but the component still sends a password |
   | `The access token has expired` | The sidecar can't renew the token. See [Troubleshooting](#troubleshooting). |

Good to know:

- The components read the token file again for every new connection. Open connections keep working when a token expires.
- The overlays let a component send the token to any server it connects to without a password (`*:*:*:*`). To allow only your server, write its host in the first field of the overlay's `template`.
- Some components need the pod's identity themselves, such as an agent that signs in to Azure OpenAI. For one that doesn't, such as Backstage, set `podAnnotations: { azure.workload.identity/skip-containers: backstage }`.
- To cut a component off from the database, set its PostgreSQL role to `NOLOGIN` and end its open connections.

## Alerts

These rules are for the Prometheus Operator. The [main README](../README.md#monitoring) shows how to scrape the metrics.

```yaml
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: cloud-auth
  namespace: <namespace>
spec:
  groups:
    - name: cloud-auth
      rules:
        - alert: CloudAuthTokenNotRenewed
          expr: cloudauth_token_expiration_timestamp_seconds - time() < 6 * 3600
          labels: { severity: warning }
          annotations:
            summary: "{{ $labels.pod }} hasn't renewed the token in {{ $labels.file }}. Time left: {{ $value | humanizeDuration }}."
        - alert: CloudAuthTokenExpired
          expr: time() > cloudauth_token_expiration_timestamp_seconds
          labels: { severity: critical }
          annotations:
            summary: "{{ $labels.pod }}'s token in {{ $labels.file }} has expired."
        - alert: CloudAuthRestarting
          expr: increase(kube_pod_init_container_status_restarts_total{container="cloud-auth"}[30m]) > 2
          labels: { severity: warning }
          annotations:
            summary: "{{ $labels.pod }} can't get its first token, so its app doesn't start."
```

`CloudAuthTokenNotRenewed` warns you while the token still works. The logs and failure metrics can't, because Azure's SDK doesn't report a failed renewal until the token's last 5 minutes.

It fires when a token has less than 6 hours left. That fits managed identities, whose tokens last 24 hours and are renewed after about 12. An app registration's tokens last only about an hour, so lower the limit to a few minutes there.

`CloudAuthRestarting` needs the metric `kube_pod_init_container_status_restarts_total` from kube-state-metrics. If you use OpenRiti's `observability-metrics-prometheus` module, add the metric to its `metricAllowlist`.

## Troubleshooting

A pod that can't get its first token stays in `Init`, and the sidecar restarts. `kubectl describe pod` shows its last log lines.

| Log | Likely cause |
|---|---|
| `not set: AZURE_CLIENT_ID…` | The pod's label or the service account's client ID is missing, or `skip-containers` names `cloud-auth` |
| `AADSTS70025` | The identity has no federated credentials |
| `AADSTS700211` | No federated credential has this cluster's issuer |
| `AADSTS700213` | No federated credential has this namespace and service account |
| `AADSTS70021` | As the two above, or the federated credential is only a few minutes old |
| `AADSTS700016` | The client ID doesn't exist in the tenant |
| `refresh failed` without an `errorCode` | The pod can't reach Entra. Check DNS, the firewall and any NetworkPolicy for HTTPS to `login.microsoftonline.com` |

When `CloudAuthTokenNotRenewed` fires, the sidecar's log usually shows no error yet, because the old token is still valid. To see why renewals fail, restart the deployment. The new pod has no token to fall back on, so its sidecar logs the error. With the default rolling update, the old pod keeps running until the new one is ready.

### When Entra refuses tokens

This happens when a federated credential is deleted or wrong, or during an Entra outage.

Running pods keep working until their token expires. New pods don't start, for example after a node upgrade, an eviction or a scale-up. A rolling update is safe, because Kubernetes keeps the old pod until the new one is ready.

Once the cause is fixed, running and new pods recover by themselves.

### Cutting off a workload

Entra can't revoke a token it has issued. Deleting the federated credential only stops new ones, so also remove the identity's access on the resource itself.

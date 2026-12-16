# planb

A Kubernetes operator for backup and restore, inspired by [Velero](https://velero.io). Velero backs up
Kubernetes resources and volumes. planb backs up **data services**:

- **PostgreSQL**: `pg_dump` (custom format) per database, or the whole server with `pg_dumpall`
- **S3 buckets**: every object of any S3-compatible bucket, optionally limited to a prefix

Backups go to any S3-compatible object store (AWS S3, MinIO, Ceph RGW, ...). There is also an optional web UI.

**Documentation: https://sina-devel.github.io/planb/**. It has a getting-started guide, a page per feature,
disaster recovery, upgrading (including the 0.3.0 move from `planb.io` to `planb.sina-devel.github.io`),
troubleshooting and a full API reference. The site's source is in [`docs/`](docs/).

## Concepts

| Kind | Velero equivalent | Purpose |
|---|---|---|
| `BackupStorageLocation` (`bsl`) | BackupStorageLocation | Bucket where backups are written; validated periodically |
| `Backup` | Backup | One-off backup of a PostgreSQL server *or* a bucket |
| `Schedule` | Schedule | Cron that creates `Backup`s from a template; supports `keepLast` |
| `Restore` | Restore | Restores a `Backup` to its original source or a different target |
| `Notifier` | — | Sends Telegram, Slack, webhook or email messages when backups/restores finish |

All resources are namespaced. A Backup refers to a storage location, and all credential Secrets live in the
same namespace.

### How it works

```
Backup CR ──> operator ──> Job (planb agent) ──stream──> s3://bucket/<prefix>/backups/<name>/
                 │                                        ├── postgres/app.dump
                 │ <── result via termination message     ├── postgres/globals.sql.gz
                 └── writes planb-backup.json ──────────> └── planb-backup.json
```

- Each backup or restore runs as a **Kubernetes Job** in the resource's namespace. The Job uses the same image in
  `agent` mode, and that image contains the PostgreSQL client tools.
- Data is **streamed**: `pg_dump | upload`, or `download | pg_restore`. Nothing is written to local disk.
- Credentials reach the Job only through `secretKeyRef` environment variables. They never appear in a CR or in
  Job args.
- The agent reports its size and item count through the container termination message. The operator then writes
  `planb-backup.json` next to the data.

### Velero-style behaviour

- **TTL**: `spec.ttl` (default `720h`, set by `--default-backup-ttl`). When it expires, the Backup *and its data* are
  deleted.
- **Deleting a Backup deletes its data.** A finalizer handles this. Data is **kept** when:
  - the Backup has the annotation `planb.sina-devel.github.io/retain-data: "true"`
  - the namespace is being deleted (protects against an accidental `kubectl delete ns`)
  - the storage location is `ReadOnly`, missing, or being deleted
- **Sync from storage**: every `syncPeriod`, each storage location imports completed backups it finds in the
  bucket that are not in the cluster yet. To restore in a new cluster (DR):
  1. Install planb.
  2. Create the same `BackupStorageLocation`, preferably with `accessMode: ReadOnly`.
  3. Wait for the backups to show up.
  4. Create a `Restore`.
- **ReadOnly locations** accept restores only: no new backups, no TTL garbage collection, no data deletion.

## Install

Images for `linux/amd64` and `linux/arm64` are published to `ghcr.io/sina-devel/planb` by GitHub Actions
(`.github/workflows/image.yaml`): `main` for the main branch, `sha-<commit>` for each commit, and `X.Y.Z` / `X.Y` for
`vX.Y.Z` tags.

```bash
helm upgrade --install planb charts/planb -n planb-system --create-namespace \
  --set image.tag=main \
  --set ui.enabled=true --set ui.auth.username=admin --set ui.auth.password='change-me'
```

To build your own image: `make docker-build docker-push IMG=registry.example.com/planb:dev`.

CRDs are under `charts/planb/crds/` and Helm installs them. Regenerate them with `make generate` after changing
`api/`.

## Usage

See [`examples/`](examples/):

```bash
kubectl apply -f examples/01-storage-location.yaml
kubectl apply -f examples/02-postgres-backup.yaml
kubectl get backups -n db -w
kubectl apply -f examples/05-restore.yaml
kubectl get restores -n db
kubectl logs -n db job/planb-backup-app-manual-1     # agent logs
```

### PostgreSQL

| Backup option | Effect |
|---|---|
| `databases: [a, b]` | One `pg_dump --format=custom` file per database |
| *(no databases)* | `pg_dumpall` of the whole server as gzipped SQL |
| `includeGlobals: true` | Also dumps roles and tablespaces (`pg_dumpall --globals-only`) |
| `extraArgs` | Appended to `pg_dump` / `pg_dumpall` |

| Restore option | Effect |
|---|---|
| `target` | Restore to another server (default: the backup's source) |
| `databases` | Restore only some of the databases |
| `databaseMapping: {app: app_copy}` | Restore under a different name |
| `createDatabase` (default `true`) | Create the target database if it is missing |
| `clean` | `pg_restore --clean --if-exists`: drop objects before recreating them |
| `restoreGlobals` | Replay roles and tablespaces first |

> A full-server (`pg_dumpall`) backup is replayed with `psql` as-is. Restore it into an **empty** server. For
> selective or in-place restores, back up specific `databases` instead.
>
> The image ships the PostgreSQL 18 client, which can dump every server version from 9.2 on. To use another client
> version, set `spec.job.image` (or `manager.agentImage` in the chart).

### Buckets

A bucket backup copies every object under `spec.bucket.prefix` into `<backup>/bucket/`, keeping relative keys. Each
backup is a full, self-contained copy, not an incremental one. Only object data and Content-Type are kept: user
metadata, tags, ACLs and older versions are not. When the source is the storage location's own bucket, planb's
backups are left out.

A restore copies the objects back to the original bucket and prefix, or to `spec.bucket.target`:

- `overwrite: false` skips keys that already exist.
- `prune: true` then deletes objects under the target prefix that are not in the backup, so the target matches the
  backup exactly. Pruning starts only after every object was copied, and never touches planb's backups when the
  target is the storage location's bucket. The number of deleted objects is in `status.deletedItems`. Without
  `prune`, a restore only adds and replaces objects.

### Notifications

A `Notifier` sends a message when Backups or Restores in its namespace finish. See
[`examples/06-notifier.yaml`](examples/06-notifier.yaml).

| Channel | Spec | Notes |
|---|---|---|
| Telegram | `telegram: {chatID, botToken}` | `apiURL` for a self-hosted Bot API server or proxy |
| Slack | `slack: {webhookURL, channel}` | Mattermost and Rocket.Chat accept the same webhook |
| Webhook | `webhook: {url \| urlSecret, headers}` | JSON body: event, kind, namespace, name, phase, message, source, size, times |
| Email | `email: {host, port, tls, from, to, credentials}` | `tls`: `StartTLS` (default, required), `TLS` or `None` |

- `events`: any of `BackupCompleted`, `BackupFailed`, `RestoreCompleted`, `RestoreFailed`. The default is failures
  only.
- `selector`: limits notifications to matching labels, e.g. `matchLabels: {planb.sina-devel.github.io/schedule: nightly}`.
- `suspend: true` pauses a Notifier.
- Delivery is at least once. Each Backup or Restore lists the Notifiers that were told in its `planb.sina-devel.github.io/notified`
  annotation, and failed deliveries are retried every minute for an hour.
- Backups that finished before the Notifier was created, or that were imported from storage, are never notified.
- To send a test message, use **Test** in the UI, or change the `planb.sina-devel.github.io/test` annotation:
  `kubectl annotate notifier -n db telegram-ops planb.sina-devel.github.io/test="$(date +%s)" --overwrite`. The result shows in
  `kubectl get notifiers` and in the Notifier's events.
- Set `manager.clusterName` in the chart to show which cluster sent a message. If a channel is reachable only
  through a proxy, set `HTTPS_PROXY` and a `NO_PROXY` that covers the cluster in `manager.extraEnv`.

### Job tuning

`spec.job` on a Backup, a Schedule template, or a Restore accepts `resources`, `nodeSelector`, `tolerations`,
`serviceAccountName`, `activeDeadlineSeconds`, `backoffLimit`, `retry` and `image`. Set `PLANB_PART_SIZE_MB` in the image
environment to raise the 64 MiB multipart chunk size. The largest streamed object is 10,000 × part size, so about
640 GiB by default.

### Retries

Network errors, timeouts, S3 rate limits (`SlowDown`, HTTP 429/503) and 5xx responses, and dropped or refused
PostgreSQL connections are retried inside the Job, at three levels:

1. **Each S3 request** is retried up to 10 times by the S3 client, with backoff of up to 15s.
2. **Each operation** is retried by `spec.job.retry` with exponential backoff and jitter:
   `{attempts: 5, initialBackoff: 2s, maxBackoff: 1m}` by default. The retried operations are each object copy,
   each listing, each dump file and each connection. Interrupted downloads resume from the last byte instead of
   starting over, and fail if the object changed meanwhile. Interrupted listings continue after the last key.
3. **The whole Job** is restarted up to `spec.job.backoffLimit` times (default 1).

Some errors are never retried: wrong credentials, access denied, a missing bucket or database, and SQL errors.
Restores replay data only once it is safe to do so. `psql`, and `pg_restore` without `clean`, are retried only when
they could not connect, because a half-applied restore cannot simply be run again. `pg_restore` with `clean` is
also retried after a connection drops part way, since it drops what the failed attempt created.

## Web UI (optional)

Enable it with `--set ui.enabled=true`. Locally, run `make run-ui` and open http://localhost:8090.

The UI lists storage locations, backups, schedules and restores, and refreshes every 5 seconds. Backups and
restores can be filtered by name, source and time range (last hour/day/week/month or a custom range). From the UI
you can:

- start a backup with **Run now** on a schedule, or create one from a JSON spec
- **Restore** a backup, with target, database mapping and clean options
- view Job logs
- pause or resume schedules
- delete backups and restores

Settings:

- `ui.readOnly`: hides mutations; the UI's RBAC becomes read-only too
- `ui.namespace`: limits the UI to one namespace
- `ui.auth.*`: basic auth; the user gets `ui.auth.role` (default `admin`). **Set authentication before exposing
  the UI through `ui.ingress`.**
- `ui.oidc.*`: sign in with an OpenID Connect provider (Keycloak, Dex, ...) instead of basic auth
- `ui.rbac`: custom roles, and the mapping of users and groups to roles, optionally per namespace

### Roles

A role is a set of permissions, each a verb on a resource. Built-in roles:

| Role | May |
|---|---|
| `viewer` | see resources and Job logs |
| `operator` | also create backups and restores, run/pause schedules, test notifiers, delete restore records |
| `admin` | everything, including deleting backups (and their data) and managing schedules, storage locations and notifiers |

Custom roles combine these permissions (`*` = all):

| Resource | Verbs |
|---|---|
| `backups`, `restores`, `storagelocations` | `view`, `create`, `delete` |
| `schedules` | `view`, `create`, `delete`, `run`, `pause` |
| `notifiers` | `view`, `create`, `delete`, `test` |
| `logs` | `view` |
| `secrets` | `create` (credentials typed into a form) |

```yaml
ui:
  oidc:
    enabled: true
    issuerURL: https://keycloak.example.com/realms/main
    clientID: planb
    clientSecret: ...
  rbac:
    defaultRole: ""            # signed-in users without a binding are denied
    roles:
      - name: db-restorer
        rules:
          - resources: [backups, restores, logs]
            verbs: [view]
          - resources: [restores]
            verbs: [create, delete]
    roleBindings:
      - role: admin
        groups: [platform-admins]
      - role: db-restorer
        groups: [db-team]
        namespaces: [db, "db-*"]
      - role: viewer
        users: [auditor@example.com]
```

The UI server checks permissions on every API call; it still uses its own ServiceAccount, so cluster RBAC is
unchanged.

The UI is a single embedded HTML file (`internal/ui/static/index.html`) with no build step. Its JSON API is under
`/api/*`.

## Monitoring

The manager serves Prometheus metrics on `:8080/metrics`: `planb_backups` and `planb_restores` by phase,
`planb_backup_last_success_timestamp_seconds`, `..._last_failure_...`, `..._last_size_bytes` and
`..._last_duration_seconds` per schedule, `planb_storage_location_available`, `planb_schedule_paused` and
`planb_notifier_ready`. They are computed from the cluster state at scrape time. The chart has a metrics Service,
and an optional `ServiceMonitor` and `PrometheusRule` (failed backups and restores, schedules without a recent
successful backup, unavailable storage locations):

```bash
helm upgrade planb charts/planb -n planb-system --reset-then-reuse-values \
  --set manager.metrics.serviceMonitor.enabled=true --set manager.metrics.prometheusRule.enabled=true
```

## Development

```bash
nix develop            # or nix-shell / direnv: go, controller-gen, helm, kind, postgresql, rclone
make tidy generate     # resolve deps, generate deepcopy + CRDs (needs network)
make test              # unit tests
make e2e               # agent end-to-end: throwaway PostgreSQL 18 + `rclone serve s3` (no docker)
make install run       # CRDs into current cluster, run the operator locally

# every feature against an installed planb in a real cluster (~10 minutes)
KUBE_CONTEXT=k3s IMAGE_PREFIX=localhost:5000/ hack/e2e-k8s.sh
```

### Try it in a local cluster

`hack/demo/` deploys a throwaway PostgreSQL (seeded `app` database, 1000 rows) and an S3 endpoint (`rclone serve
s3`) into the `planb-demo` namespace, with a storage location pointing at it. It then backs up the database and a
bucket, and restores both next to the originals:

```bash
kubectl apply -f hack/demo/infra.yaml
kubectl wait -n planb-demo --for=condition=Available deploy --all
kubectl get bsl -n planb-demo -w        # wait for Available (re-checked every minute)
kubectl apply -f hack/demo/backup.yaml
kubectl get backups -n planb-demo -w
kubectl apply -f hack/demo/restore.yaml
kubectl get restores -n planb-demo -w

# compare: app vs app_restored, media/uploads/ vs media/restored/
kubectl exec -n planb-demo deploy/postgres -- psql -U postgres -d app_restored -c 'select count(*) from customers'
kubectl exec -n planb-demo deploy/s3 -c s3 -- find /data/media /data/backups -type f

kubectl delete ns planb-demo            # clean up
```

If the cluster cannot pull from Docker Hub, push `postgres:18-alpine` and `rclone/rclone:1.75` to a reachable registry
and rewrite the `image:` lines, e.g. `sed 's#image: #image: localhost:5000/#' hack/demo/infra.yaml | kubectl apply -f -`.

Layout:

```
api/v1alpha1/        CRD types
cmd/planb/           single binary: manager | agent | ui
internal/controller/ reconcilers (backup, restore, schedule, storage location)
internal/agent/      data movers run inside Jobs (pg_dump/pg_restore, bucket copy)
internal/storage/    S3 client (minio-go)
internal/task/       operator <-> agent contract
internal/ui/         UI server + embedded page
internal/auth/       UI sign-in providers (none, basic, OIDC), sessions, roles
internal/metrics/    Prometheus collector
charts/planb/        Helm chart (CRDs in crds/)
```

## Roadmap

- Client-side encryption of backups (age/AES) and checksums in metadata
- More databases (MySQL/MariaDB, MongoDB, Redis)
- Point-in-time recovery for PostgreSQL (WAL archiving)

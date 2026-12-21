# remote-cache

Self-hosted remote cache server for [Nx](https://nx.dev) (Nx's published
OpenAPI cache contract, Nx 20.8+) and for Bazel-style HTTP cache clients such
as sbt 2. Supports disk and S3 backends, an optional local disk tier in front
of the backend, role-based multi-user auth, and a two-level cache split
(`main`/`pr`) so PR builds cannot corrupt the main-branch cache.

## Protocol

| Method | Path                | Notes                                          |
|--------|---------------------|------------------------------------------------|
| GET    | `/v1/cache/{hash}`  | Download artifact (`application/octet-stream`) |
| PUT    | `/v1/cache/{hash}`  | Upload artifact; `Content-Length` required; no overwrite (returns 409) |
| HEAD   | `/v1/cache/{hash}`  | Existence check                                |
| GET    | `/health`           | Liveness                                       |
| GET    | `/metrics`          | Prometheus metrics                             |

### Bazel HTTP cache (sbt 2)

The [bazel-remote](https://github.com/buchgr/bazel-remote#http11-rest-api)
HTTP/1.1 API, which is what sbt 2's remote cache client speaks:

| Method           | Path           | Notes                                              |
|------------------|----------------|----------------------------------------------------|
| GET, PUT         | `/ac/{sha256}` | Action results, stored as opaque bytes             |
| HEAD, GET, PUT   | `/cas/{sha256}`| Blobs. A PUT must hash to its key, else `400`      |

- Hashes are 64 lowercase hex characters (SHA-256); anything else is `400`.
- A `/cas` PUT to existing content answers `200` (never `409`) after the digest
  check: clients upload concurrently and treat any other status as a failure.
- An `/ac` PUT atomically replaces the entry in the caller's own level. `ci-main`
  can only replace `main`, `ci-pr` only `pr`, so the poisoning boundary is
  unchanged, and a rebuild repairs an action result whose blobs expired.
  `/ac` is always read from the backend, never from the disk tier.
- `HEAD` asks the backend, not the disk tier: sbt skips the upload when HEAD
  says the blob exists.
- `Content-Length` is optional. Bodies are staged in `SPOOL_DIR`; the bytes
  staged by concurrent uploads are capped (`BAZEL_MAX_SPOOL_BYTES`, each upload
  reserves its `Content-Length`, or the route limit for chunked bodies), and no
  single credential may hold more than `BAZEL_MAX_SPOOL_BYTES_PER_USER`, so a
  slow upload cannot starve other roles. An upload beyond a cap answers `503`,
  which makes sbt back off. A declared
  length over `BAZEL_MAX_BLOB_BYTES` / `BAZEL_MAX_ACTION_RESULT_BYTES` answers
  `413` at once; a chunked body is cut off at the limit with `413` and the
  connection closed. A body that sends nothing for `BAZEL_UPLOAD_IDLE_TIMEOUT`
  or takes longer than `BAZEL_UPLOAD_MAX_DURATION` answers `408`; the idle
  deadline restarts with every read. Downloads use the same idle timeout: a
  client that makes no progress reading for that long is disconnected; time
  spent waiting on storage does not count. A malformed or
  truncated body answers `400`, a server-side storage failure `500`. The spool
  directory is emptied at startup.
- A read-only role's PUT answers `403`. sbt then stops writing for the rest
  of the session and keeps reading.

Bazel traffic is counted separately: `cache_bazel_hits_total{kind,level,role}`,
`cache_bazel_misses_total{kind,role}` and
`cache_bazel_writes_total{kind,level,role,result}`, with `kind` `ac` or `cas`.
Write results are `ok`, `exists`, `forbidden`, `full`, `unavailable`, `error`,
`digest_mismatch`, `too_large`, `overloaded`, `timeout` and `bad_body`. Nx
writes keep their original results: `ok`, `conflict`, `forbidden` and `error`.

### Storage layout

Each protocol has its own namespace, named by this server rather than by the
protocols: `nx/<hash>`, `bazel/action/<hash>` and `bazel/blob/<hash>`, under
the `main/` or `pr/` level. Nothing in one namespace can collide with another.

## Auth

`Authorization: Bearer <username>:<secret>` or
`Authorization: Basic base64(<username>:<secret>)` on every route. The
server splits on the first colon, looks the user up in the users config, and
applies their role. Unknown user / wrong secret / missing header → **401**.
Read-only role attempting a write → **403** (so Nx can distinguish bad
credentials from permission denied).

Encode the same string into Nx:

```sh
export NX_SELF_HOSTED_REMOTE_CACHE_ACCESS_TOKEN="ci-main:<secret>"
```

### sbt 2

sbt 2.1 needs the plugin `addSbtPlugin("org.scala-sbt" % "sbt-remote-cache" % "2.1.2")`
(without it `remoteCache` is silently ignored). Then pass the credentials as a
header, from the environment rather than the build file:

```scala
Global / remoteCache := Some(uri("https://cache.example.com"))
Global / remoteCacheHeaders := Seq(s"Authorization=Basic ${sys.env("CACHE_BASIC")}")
Global / remoteCacheUploadResults := sys.env.contains("CI_MAIN")
```

`CACHE_BASIC` is `base64(<username>:<secret>)`. Credentials in the URL
(`https://user:secret@host`, percent-encoded) work too. Use `https`: sbt warns
that `http` sends credentials in clear text.

### Trust model

The `main`/`pr` split is the defence against cache poisoning (see
[CREEP](https://nx.dev/blog/creep-vulnerability-build-cache-security)): what
`ci-pr` writes is never read by `ci-main`, so a malicious pull request cannot
influence a main-branch build.

- Only trusted main-branch jobs may hold `ci-main` credentials. **PR jobs,
  including ones from forks, must never receive them.** They get `ci-pr` or
  nothing.
- `pr` is shared by all pull requests: a PR job can still poison what other PR
  builds read. Nothing a `developer` or a main-branch job reads comes from it.
- Jobs on the default branch that only read use `ci-main-read`, never `ci-pr`,
  which also reads the untrusted `pr` level.
- Developers get `developer`: read-only, `main` level only. Give each developer their own user and token.
- `developer-pr` is `developer` plus the untrusted `pr` level, for testing PR builds locally. A local build can then run PR-written results, so grant it per user and only for that.

## Roles & cache levels

Two storage levels: `main` (production / main-branch artifacts) and `pr`
(per-PR builds). Five roles:

| Role           | Reads from        | Writes to | Write refusal |
|----------------|-------------------|-----------|---------------|
| `ci-main`      | `main` only       | `main`    | n/a           |
| `ci-main-read` | `main` only       | (none)    | 403           |
| `ci-pr`        | `main` → `pr`     | `pr`      | n/a           |
| `developer`    | `main` only       | (none)    | 403           |
| `developer-pr` | `main` → `pr`     | (none)    | 403           |

Only `ci-pr` and `developer-pr` fall back from `main` to `pr`, so a pull request can influence other pull request builds and the local builds of `developer-pr` users, and nothing else.

## Users config

YAML file, hot-reloaded every 60 seconds (mtime poll, broken files are
ignored — last good config keeps serving). Passwords are stored as bcrypt
hashes, never plaintext:

```yaml
users:
  - username: ci-main
    password: "$2a$12$..."   # bcrypt hash
    role: ci-main
  - username: ci-pr-bot
    password: "$2a$12$..."
    role: ci-pr
  - username: alice
    password: "$2a$12$..."
    role: developer
```

The loader rejects any value that isn't a valid bcrypt hash, so accidental
plaintext entries fail fast at startup (the error names the user, never the
value).

### Verification cost

Every request carries the credentials, and bcrypt verification costs
milliseconds of CPU at cost 12, the only cost the users file accepts.
To keep bursty build traffic cheap, a successful verification is cached in
memory for 5 minutes (at most 1024 entries). The cache key is an HMAC-SHA256,
under a random per-process key, of username, stored hash and presented
password, so plaintext is never kept. Editing a user's hash in the users file
invalidates their entry at the next reload and removing a user rejects them
immediately, because the lookup happens before the cache. Concurrent first
requests with the same credential share one bcrypt verification.

Only successes are cached. Requests with an unknown username or a wrong token
still pay a full bcrypt, which keeps timing uniform: unknown usernames are
verified against a dummy cost-12 hash. This also means an unauthenticated flood
costs the server CPU; rate-limit it at the gateway if the endpoint is exposed.

### Generating password hashes

Use the bundled helper; input comes from stdin or `-file`, never argv:

```sh
go build -o bin/remote-cache-hashpw ./cmd/remote-cache-hashpw
umask 077
head -c32 /dev/urandom | base64 | tr -d '=+/\n' > token   # random token
./bin/remote-cache-hashpw -file token      # bcrypt hash for the users file
./bin/remote-cache-hashpw < token          # same, from stdin
./bin/remote-cache-hashpw                  # prompts with no echo
```

Or use `htpasswd` if it's already in your toolbox:

```sh
htpasswd -nBC 12 user | cut -d: -f2
```

Both produce bcrypt hashes that this server accepts.

## Configuration

| Env var              | Default       | Purpose                                              |
|----------------------|---------------|------------------------------------------------------|
| `LISTEN_ADDR`        | `:3000`       | Bind address                                         |
| `STORAGE_BACKEND`    | `disk`        | `disk` or `s3`                                       |
| `CACHE_DIR`          | `./data`      | Disk-backend root (creates `main/`, `pr/` subdirs)   |
| `S3_BUCKET`          | (required)    | S3 bucket when backend is `s3`                       |
| `S3_PREFIX`          | (empty)       | Optional key prefix; final keys are `<prefix>main/<namespace>/...` |
| `USERS_CONFIG_FILE`  | (required)    | Path to users YAML                                   |
| `CACHE_MAX_BYTES`    | (off)         | Size cap of the `disk` backend; the least recently read files go first. Not combinable with `DISK_CACHE_DIR` |
| `DISK_CACHE_DIR`     | (off)         | Enables the disk tier; its root (`main/`, `pr/` subdirs) |
| `DISK_CACHE_MAX_BYTES` | (required with `DISK_CACHE_DIR`) | Size cap of the disk tier      |
| `SPOOL_DIR`          | `os.TempDir()`| Parent of the Bazel upload staging directory         |
| `NX_MAX_ARTIFACT_BYTES` | `536870912` | Largest Nx `PUT /v1/cache/{hash}`; larger answers `413`. Nx uploads are staged and use the `BAZEL_UPLOAD_*` deadlines and spool caps |
| `BAZEL_MAX_BLOB_BYTES` | `536870912` | Largest `/cas` upload                                |
| `BAZEL_MAX_ACTION_RESULT_BYTES` | `4194304` | Largest `/ac` upload                        |
| `BAZEL_MAX_SPOOL_BYTES` | `1073741824` | Cap on bytes staged by concurrent uploads, in total |
| `BAZEL_MAX_SPOOL_BYTES_PER_USER` | half of the total | Cap per credential, so CI agents sharing one login share one cap; at least the largest of the three upload limits, at most the total |
| `BAZEL_UPLOAD_IDLE_TIMEOUT` | `30s`  | Upload read and download write deadline, renewed on every read or write |
| `BAZEL_UPLOAD_MAX_DURATION` | `10m`  | Longest an upload body may take in total             |
| `S3_USE_PATH_STYLE`  | `false`       | `true` for S3-compatible endpoints needing path-style addressing (set the endpoint with `AWS_ENDPOINT_URL_S3`) |

AWS credentials use the default credential chain (env vars, profile via
`AWS_PROFILE`, or IRSA in EKS). No backend-specific flags needed — the SDK
picks IRSA up automatically when the pod has the right service account
annotations.

## Disk tier

Set `DISK_CACHE_DIR` and `DISK_CACHE_MAX_BYTES` to put a local disk cache in
front of each level's backend (typically S3). Off by default.

- The tier holds only immutable content: Bazel blobs and Nx artifacts. Bazel
  action results bypass it.
- Reads try the disk first; a miss streams from the backend and fills the disk
  as it goes. The disk entry only appears once the whole object was read, so
  aborted downloads leave nothing behind. Existence checks (`HEAD`) go to the
  backend.
- Staging files left by a crashed process are deleted at startup.
- Every fill reserves capacity first and at most one fill runs per object. With
  no capacity, or a fill already running, the object is served from the backend
  without being kept.
- Writes succeed only after the backend has the object. The Bazel routes then
  refresh the disk straight away, as do Nx uploads, which are staged and so
  can be rewound. A failed backend write drops the disk copy too, since it
  may have committed before failing.
- A background janitor deletes the least recently read files once files plus
  reservations exceed the cap, or a fill was refused for lack of room, down to
  90% of the cap. Objects over a tenth of the cap are not kept. Entries can be
  lost at any time; the backend is the source of truth.
- `main` and `pr` get separate tiers sharing one cap, so the role routing is
  unchanged.

## Local development

```sh
mise install
scripts/ci/install-tools.sh   # checksum-pinned helm and kubeconform into .bin/
go build -o bin/remote-cache .

go build -o bin/remote-cache-hashpw ./cmd/remote-cache-hashpw
CI_PASSWORD="$(openssl rand -hex 16)"
DEV_PASSWORD="$(openssl rand -hex 16)"
{
  echo "users:"
  echo "  - username: ci-main"
  echo "    password: \"$(echo "$CI_PASSWORD" | ./bin/remote-cache-hashpw)\""
  echo "    role: ci-main"
  echo "  - username: dev"
  echo "    password: \"$(echo "$DEV_PASSWORD" | ./bin/remote-cache-hashpw)\""
  echo "    role: developer"
} > users.dev.yaml

USERS_CONFIG_FILE=./users.dev.yaml ./bin/remote-cache
```

Then:

```sh
curl -X PUT -H "Authorization: Bearer ci-main:$CI_PASSWORD" --data-binary @some.tar http://localhost:3000/v1/cache/abc
curl -H "Authorization: Bearer dev:$DEV_PASSWORD" http://localhost:3000/v1/cache/abc -o out.tar

h=$(sha256sum some.tar | cut -d' ' -f1)
curl -u "ci-main:$CI_PASSWORD" -X PUT --data-binary @some.tar http://localhost:3000/cas/$h
```

## Tests

```sh
go test ./...
```

## Layout

```
.
├── main.go                # server bootstrap
├── cmd/
│   └── remote-cache-hashpw/   # helper binary: prints bcrypt hash for a password
└── internal/
    ├── auth/              # Role, Level, User, Authenticator, middleware
    ├── store/             # Store interface + DiskStore + S3Store + TieredStore + Janitor
    ├── cache/             # role-aware router over two Stores, key namespaces, Access outcomes
    ├── config/            # YAML users loader + hot-reload watcher
    ├── metrics/           # Prometheus registry + per-protocol recorders
    ├── settings/          # environment parsing, defaults and validation
    ├── upload/            # upload staging: spool budget, deadlines, sha256
    └── server/            # Nx and Bazel HTTP adapters over cache.Access
```

Dependency direction: `server → cache → store`, `server → upload`,
`server → auth`, `metrics → cache` (recorders implement `cache.Recorder`),
`settings → server` (for its limits), `config → auth` (config snapshots
satisfy `auth.UserSource`). Only `main` and `settings` import `server`.

## Deployment (Kubernetes)

### Migrating from the earlier `cache-nx` chart

Nothing was deployed from it, so install fresh rather than upgrading:

- The chart, resource names and the `app.kubernetes.io/name` selector changed
  with the rename; a `helm upgrade` would try to change immutable selectors.
- The ServiceAccount name follows the release name, so an IRSA trust policy that
  names the old ServiceAccount must be updated to the new one.
- Nx entries moved under the `nx/` key prefix. An existing bucket or cache
  directory is not read at the old keys: expect a cold Nx cache.

The Helm chart lives at `deploy/helm/remote-cache/` and is published to the
internal ChartMuseum on release. Minimal install on EKS with IRSA + S3:

```sh
kubectl create secret generic remote-cache-users \
  --from-file=users.yaml=./users.prod.yaml

helm install remote-cache ./deploy/helm/remote-cache \
  --set serviceAccount.roleArn=arn:aws:iam::123456789012:role/remote-cache \
  --set storage.s3.bucket=my-remote-cache \
  --set users.existingSecret=remote-cache-users
```

The IRSA role needs `s3:GetObject` and `s3:PutObject` on
`arn:aws:s3:::<bucket>/*` and `s3:ListBucket` on `arn:aws:s3:::<bucket>`.
Without `s3:ListBucket`, S3 answers a missing key with `403` instead of `404`
and every cache miss becomes an error.

To inline users into the chart instead of managing a separate Secret:

```sh
helm install remote-cache ./deploy/helm/remote-cache \
  --set serviceAccount.roleArn=arn:... \
  --set storage.s3.bucket=my-remote-cache \
  --set-file users.inline=./users.prod.yaml
```

Keep everything on one volume, with no S3 (`storage.backend=disk`): the pod becomes a
single-replica StatefulSet with a `data` volume and a size cap. The janitor
evicts the least recently read objects, the whole `pr` level before any `main`
object, so uploads of pull requests cannot push `main` entries out. A write that
does not fit waits for an eviction pass; a `pr` write never evicts `main`, so
when only `main` entries could make room, or the object is larger than the cap,
the write is refused with 403 (sbt then stops writing for the session but keeps
reading; a 5xx would stop its reads too).
The chart refuses `replicas > 1`, a disk tier in this mode, and a
`storage.disk.maxBytes` above 90% of `storage.disk.size` (same rule for
`diskTier.maxBytes`).

```sh
helm install remote-cache ./deploy/helm/remote-cache \
  --set storage.backend=disk --set storage.disk.size=60Gi \
  --set storage.disk.maxBytes=48318382080 --set users.existingSecret=remote-cache-users
```

Enable the disk tier (switches the Deployment to a StatefulSet with one
volume per replica, so replicas keep separate warm caches across restarts and
can scale out; keep `maxBytes` below the volume size):

```sh
--set diskTier.enabled=true --set diskTier.size=20Gi --set diskTier.maxBytes=17179869184
```

Chart values worth knowing:

- `gateway.*` renders a Gateway API `HTTPRoute` instead of an Ingress (the two
  are mutually exclusive); `parentRefs` is required. TLS is the gateway's.
  `gateway.paths` (and the default ingress paths) expose only the cache API and
  `/health`; `/metrics` stays on the Service for the ServiceMonitor.
- `image.tag` defaults to the chart's `appVersion`; `image.digest` (`sha256:...`) takes precedence and pins the image.
- `serviceAccount.name` defaults to the release's full name; `roleArn` is the
  IRSA role.
- `storage.backend` is `disk` or `s3`. `storage.s3.prefix` is optional (keys
  are `<prefix>main/nx/<hash>` and `<prefix>main/bazel/...`); set
  `storage.s3.region` where no region is discoverable.
- Set exactly one of `users.existingSecret` and `users.inline`; inline YAML is
  rendered into a Secret.
- `extraEnv` is a list of Kubernetes `EnvVar`s appended to the container.
- `diskTier.maxBytes`, `bazel.maxBlobBytes`, `bazel.maxActionResultBytes`,
  `bazel.maxSpoolBytes`, `bazel.maxSpoolBytesPerUser`, `bazel.uploadIdleTimeout`,
  `bazel.uploadMaxDuration` and `nx.maxArtifactBytes` map to the variables
  above; zero or empty keeps the server default. `bazel.spool.sizeLimit` is the
  spool volume and must exceed `bazel.maxSpoolBytes`. Spool caps apply per
  credential, so raise `bazel.maxSpoolBytesPerUser`, `bazel.maxSpoolBytes` and
  `bazel.spool.sizeLimit` together when many CI agents share one login.

Enable Prometheus scraping (requires the Prometheus Operator CRDs):

```sh
--set metrics.serviceMonitor.enabled=true
```

## Image and release

`ci.yml` runs on pull requests, `main` and release tags: Go tests and vet, chart
lint and kubeconform, the BCI image build, smoke test, a blocking Trivy secret
scan, a report-only Trivy vulnerability scan, and Zizmor. Pushing a `<major>.<minor>.<patch>` tag (no `v`
prefix) on a commit that is on `main` then signs and pushes
`quay.io/stackstate/remote-cache:<tag>` and publishes the chart, packaged with
that tag as its version and appVersion, to the internal ChartMuseum. Chart
`image.tag` defaults to the chart's `appVersion`.

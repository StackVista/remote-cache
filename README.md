# cache-nx

Self-hosted remote cache server for [Nx](https://nx.dev), implementing Nx's
published OpenAPI cache contract (Nx 20.8+). Supports disk and S3 backends,
role-based multi-user auth, and a two-level cache split (`main`/`pr`) so PR
builds cannot corrupt the main-branch cache.

## Protocol

| Method | Path                | Notes                                          |
|--------|---------------------|------------------------------------------------|
| GET    | `/v1/cache/{hash}`  | Download artifact (`application/octet-stream`) |
| PUT    | `/v1/cache/{hash}`  | Upload artifact; `Content-Length` required; no overwrite (returns 409) |
| HEAD   | `/v1/cache/{hash}`  | Existence check                                |
| GET    | `/health`           | Liveness                                       |
| GET    | `/metrics`          | Prometheus metrics                             |

## Auth

`Authorization: Bearer <username>:<secret>` on every `/v1/cache` route. The
server splits on the first colon, looks the user up in the users config, and
applies their role. Unknown user / wrong secret / missing header → **401**.
Read-only role attempting a write → **403** (so Nx can distinguish bad
credentials from permission denied).

Encode the same string into Nx:

```sh
export NX_SELF_HOSTED_REMOTE_CACHE_ACCESS_TOKEN="ci-main:<secret>"
```

## Roles & cache levels

Two storage levels: `main` (production / main-branch artifacts) and `pr`
(per-PR builds). Three roles:

| Role        | Reads from        | Writes to | Write refusal |
|-------------|-------------------|-----------|---------------|
| `ci-main`   | `main` only       | `main`    | n/a           |
| `ci-pr`     | `main` → `pr`     | `pr`      | n/a           |
| `developer` | `main` → `pr`     | (none)    | 403           |

Reads try `main` first; for non-`ci-main` roles, a miss falls back to `pr`.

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
plaintext entries fail fast at startup.

### Generating password hashes

Use the bundled helper:

```sh
go build -o bin/cache-nx-hashpw ./cmd/cache-nx-hashpw
./bin/cache-nx-hashpw                  # prompts with no echo
echo 'hunter2' | ./bin/cache-nx-hashpw # accepts piped input for scripts
./bin/cache-nx-hashpw -cost 14         # raise cost factor (default 12)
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
| `S3_PREFIX`          | (empty)       | Optional key prefix; final keys are `<prefix>main/<hash>` |
| `USERS_CONFIG_FILE`  | (required)    | Path to users YAML                                   |

AWS credentials use the default credential chain (env vars, profile via
`AWS_PROFILE`, or IRSA in EKS). No backend-specific flags needed — the SDK
picks IRSA up automatically when the pod has the right service account
annotations.

## Local development

```sh
mise install
go build -o bin/cache-nx .

go build -o bin/cache-nx-hashpw ./cmd/cache-nx-hashpw
{
  echo "users:"
  echo "  - username: ci-main"
  echo "    password: \"$(echo -n devpw-main | ./bin/cache-nx-hashpw -cost 4)\""
  echo "    role: ci-main"
  echo "  - username: dev"
  echo "    password: \"$(echo -n devpw-dev | ./bin/cache-nx-hashpw -cost 4)\""
  echo "    role: developer"
} > users.dev.yaml

USERS_CONFIG_FILE=./users.dev.yaml ./bin/cache-nx
```

Then:

```sh
curl -X PUT -H 'Authorization: Bearer ci-main:devpw-main' --data-binary @some.tar http://localhost:3000/v1/cache/abc
curl -H 'Authorization: Bearer dev:devpw-dev' http://localhost:3000/v1/cache/abc -o out.tar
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
│   └── cache-nx-hashpw/   # helper binary: prints bcrypt hash for a password
└── internal/
    ├── auth/              # Role, Level, User, Authenticator, middleware
    ├── store/             # Store interface + DiskStore + S3Store
    ├── cache/             # role-aware router over two Stores
    ├── config/            # YAML users loader + hot-reload watcher
    ├── metrics/           # Prometheus registry + counters/histograms
    └── server/            # HTTP handlers wiring the above together
```

Dependency direction: `server → cache → store`, `server → auth`,
`config → auth` (config snapshots satisfy `auth.UserSource`). Nothing imports
`server`; nothing in `internal/*` imports `main`.

## Deployment (Kubernetes)

The Helm chart lives at `deploy/helm/cache-nx/`. Minimal install on EKS with
IRSA + S3:

```sh
kubectl create secret generic cache-nx-users \
  --from-file=users.yaml=./users.prod.yaml

helm install cache-nx ./deploy/helm/cache-nx \
  --set serviceAccount.roleArn=arn:aws:iam::123456789012:role/cache-nx \
  --set storage.s3.bucket=my-nx-cache \
  --set users.existingSecret=cache-nx-users
```

The IRSA role needs `s3:GetObject`, `s3:PutObject`, `s3:HeadObject` on
`arn:aws:s3:::<bucket>/*` (and `s3:ListBucket` is not required).

To inline users into the chart instead of managing a separate Secret:

```sh
helm install cache-nx ./deploy/helm/cache-nx \
  --set serviceAccount.roleArn=arn:... \
  --set storage.s3.bucket=my-nx-cache \
  --set-file users.inline=./users.prod.yaml
```

Enable Prometheus scraping (requires the Prometheus Operator CRDs):

```sh
--set metrics.serviceMonitor.enabled=true
```

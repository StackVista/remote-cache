#!/usr/bin/env bash
set -euo pipefail
image="$1"
work="$(mktemp -d)"
trap 'docker rm --force "$container" >/dev/null 2>&1 || true; rm -rf "$work"' EXIT
container=""
cat > "$work/users.yaml" <<'YAML'
users:
  - username: smoke
    password: "$2a$12$1DTWN1cr6FSFtJL6flNl5ukm0aIs.yxmdEq1xSu.OvKOqKPxnsVNu"
    role: developer
YAML
chmod 644 "$work/users.yaml"
container="$(docker run --detach --platform linux/amd64 --read-only --cap-drop ALL --security-opt no-new-privileges \
  --env STORAGE_BACKEND=disk --env CACHE_DIR=/tmp/data --env SPOOL_DIR=/tmp/spool \
  --tmpfs /tmp:rw,size=64m,uid=65532,gid=65532 \
  --volume "$work/users.yaml:/etc/remote-cache/users.yaml:ro" \
  --publish 127.0.0.1::3000 "$image")"
port="$(docker port "$container" 3000/tcp | sed 's/.*://')"
for attempt in {1..30}; do
  if curl --fail --silent --output /dev/null "http://127.0.0.1:${port}/health"; then
    status="$(curl --silent --output /dev/null --write-out '%{http_code}' "http://127.0.0.1:${port}/ac/$(printf 'a%.0s' {1..64})")"
    test "$status" = 401
    exit 0
  fi
  sleep 1
done
docker logs "$container"
exit 1

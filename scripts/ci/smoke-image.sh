#!/usr/bin/env bash
set -euo pipefail
image="$1"
work="$(mktemp -d)"
trap 'docker rm --force "$container" >/dev/null 2>&1 || true; docker rmi remote-cache-hashpw:smoke >/dev/null 2>&1 || true; rm -rf "$work"' EXIT
container=""
docker build --quiet --platform linux/amd64 --target hashpw --tag remote-cache-hashpw:smoke . >/dev/null
password="$(openssl rand -hex 16)"
hash="$(printf '%s\n' "$password" | docker run --rm --interactive remote-cache-hashpw:smoke /out/remote-cache-hashpw)"
printf 'users:\n  - username: smoke\n    password: "%s"\n    role: developer\n' "$hash" > "$work/users.yaml"
chmod 644 "$work/users.yaml"
container="$(docker run --detach --platform linux/amd64 --read-only --cap-drop ALL --security-opt no-new-privileges \
  --env STORAGE_BACKEND=disk --env CACHE_DIR=/tmp/data --env SPOOL_DIR=/tmp/spool \
  --tmpfs /tmp:rw,size=64m,uid=65532,gid=65532 \
  --volume "$work/users.yaml:/etc/remote-cache/users.yaml:ro" \
  --publish 127.0.0.1::3000 "$image")"
port="$(docker port "$container" 3000/tcp | sed 's/.*://')"
for _ in {1..30}; do
  if curl --fail --silent --output /dev/null "http://127.0.0.1:${port}/health"; then
    url="http://127.0.0.1:${port}/ac/$(printf 'a%.0s' {1..64})"
    test "$(curl --silent --output /dev/null --write-out '%{http_code}' "$url")" = 401
    test "$(curl --silent --output /dev/null --write-out '%{http_code}' --user "smoke:${password}" "$url")" = 404
    exit 0
  fi
  sleep 1
done
docker logs "$container"
exit 1

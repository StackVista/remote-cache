#!/usr/bin/env bash
set -euo pipefail

helm_version=v3.22.0
kubeconform_version=v0.8.0

bin_dir="${BIN_DIR:-$PWD/.bin}"
mkdir -p "$bin_dir"
bin_dir="$(cd "$bin_dir" && pwd)"
work_dir="$(mktemp -d)"
trap 'rm -rf "$work_dir"' EXIT
cd "$work_dir"

case "$(uname -m)" in
  x86_64) arch=amd64 ;;
  arm64|aarch64) arch=arm64 ;;
  *) echo "Unsupported architecture: $(uname -m)" >&2; exit 1 ;;
esac
os="$(uname -s | tr '[:upper:]' '[:lower:]')"

install_archive() {
  local url="$1" checksums="$2" binary="$3" archive="${1##*/}"
  curl --fail --silent --show-error --location "$url" -o "$archive"
  curl --fail --silent --show-error --location "$checksums" -o checksums.txt
  python3 - "$archive" <<'PY'
import hashlib, pathlib, sys
archive = pathlib.Path(sys.argv[1])
lines = pathlib.Path("checksums.txt").read_text().splitlines()
expected = [line.split()[0] for line in lines
            if len(line.split()) == 1 or line.split()[-1].lstrip("*") == archive.name]
if len(expected) != 1 or hashlib.sha256(archive.read_bytes()).hexdigest() != expected[0]:
    raise SystemExit(f"Checksum verification failed: {archive.name}")
PY
  tar -xzf "$archive"
  install -m 0755 "$binary" "$bin_dir/$(basename "$binary")"
}

helm_archive="helm-${helm_version}-${os}-${arch}.tar.gz"
install_archive "https://get.helm.sh/${helm_archive}" "https://get.helm.sh/${helm_archive}.sha256sum" "${os}-${arch}/helm"
install_archive "https://github.com/yannh/kubeconform/releases/download/${kubeconform_version}/kubeconform-${os}-${arch}.tar.gz" \
  "https://github.com/yannh/kubeconform/releases/download/${kubeconform_version}/CHECKSUMS" kubeconform

if [[ -n "${GITHUB_PATH:-}" ]]; then
  printf '%s\n' "$bin_dir" >> "$GITHUB_PATH"
fi

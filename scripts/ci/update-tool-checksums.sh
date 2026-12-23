#!/usr/bin/env bash
set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/install-tools.sh"
platforms=(linux-amd64 linux-arm64 darwin-amd64 darwin-arm64)

fetch() {
  curl --fail --silent --show-error --location "$1"
}

while read -r tool version; do
  case "$tool" in
    helm) for p in "${platforms[@]}"; do
            sum="$(fetch "https://get.helm.sh/helm-${version}-${p}.tar.gz.sha256sum" | awk '{ print $1 }')"
            printf 'helm-%s %s\n' "$p" "$sum"
          done ;;
    kubeconform)
          list="$(fetch "https://github.com/yannh/kubeconform/releases/download/${version}/CHECKSUMS")"
          for p in "${platforms[@]}"; do
            sum="$(awk -v f="kubeconform-${p}.tar.gz" '$2 == f { print $1 }' <<< "$list")"
            printf 'kubeconform-%s %s\n' "$p" "$sum"
          done ;;
  esac
done < <(bash "$script" --print-versions) > "${script}.sums"

if grep -Evq '^[a-z]+-[a-z]+-[a-z0-9]+ [0-9a-f]{64}$' "${script}.sums" || [[ "$(wc -l < "${script}.sums")" -ne 8 ]]; then
  echo "Incomplete or malformed upstream checksums" >&2
  rm -f "${script}.sums"
  exit 1
fi

awk -v sums="${script}.sums" '
  $0 == "checksums='\''" { print; while ((getline line < sums) > 0) print line; skip = 1; next }
  skip && $0 == "'\''" { skip = 0 }
  !skip
' "$script" > "${script}.new"
rm -f "${script}.sums"
cat "${script}.new" > "$script"
rm -f "${script}.new"

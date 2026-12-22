#!/usr/bin/env bash
# Regenerate third_party/idp-eii from an idp-eii checkout (design docs/adr/host-surface-handler-design.md 2.1, ADR-0001 D298).
# The copy is byte for byte what the commit holds (read from git, not from the working tree) and is never edited here.
# Usage: bash third_party/update-idp-eii.sh CHECKOUT [COMMIT]     (default commit: the one SOURCE names)
set -euo pipefail
checkout="$(cd "${1:?usage: update-idp-eii.sh CHECKOUT [COMMIT]}" && pwd)"
cd "$(dirname "$0")"
commit="${2:-$(sed -n 's/^commit //p' idp-eii/SOURCE)}"
commit="$(git -C "$checkout" rev-parse --verify "${commit:?no commit}^{commit}")"
packages=(a2ui a2ui/agui binding catalog surface validate contract)
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
{
  printf '%s\n' go.mod LICENSE catalog/catalog.json catalog/component-graph.schema.json catalog/currencies.json contract/golden.json
  for p in "${packages[@]}"; do
    git -C "$checkout" ls-tree --name-only "$commit" "$p/" | grep '\.go$' | grep -v '_test\.go$'
  done
} | LC_ALL=C sort -u > "$tmp/files"
umask 022
while read -r f; do
  mkdir -p "$tmp/copy/$(dirname "$f")"
  git -C "$checkout" show "$commit:$f" > "$tmp/copy/$f"
done < "$tmp/files"
{
  echo "# A copy of github.com/idp-xyz/idp-eii made by third_party/update-idp-eii.sh. Do not edit: change idp-eii and copy again."
  echo "commit $commit"
  (cd "$tmp/copy" && xargs sha256sum < "$tmp/files")
} > "$tmp/SOURCE"
rm -rf idp-eii && mv "$tmp/copy" idp-eii && mv "$tmp/SOURCE" idp-eii/SOURCE
chmod 755 idp-eii
echo "OK: idp-eii $commit, $(wc -l < "$tmp/files") files"

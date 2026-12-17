#!/usr/bin/env bash
# Release-gate checks for user-facing documentation and examples:
#   1. config/samples and documented MigraineRelease YAML blocks use apiVersion v1.
#   2. Every `make <target>` referenced in README/docs exists in the Makefile.
#   3. Local paths passed to `kubectl apply -f/-k` in README/docs exist.
#   4. Relative Markdown links in README and the operational guides resolve.
#   5. Every Ready-condition Reason constant in api/v1 is documented.
set -euo pipefail

cd "$(dirname "$0")/.."

DOCS=(README.md docs/guarantees.md docs/production.md docs/upgrade.md)
fail() { echo "FAIL: $*" >&2; exit 1; }

for f in "${DOCS[@]}"; do
  [[ -f "$f" ]] || fail "missing documentation file: $f"
done

# 1a. Shipped sample manifests must all use the v1 API.
shopt -s nullglob
samples=(config/samples/*.yaml)
(( ${#samples[@]} > 0 )) || fail "no sample manifests found in config/samples"
for sample in "${samples[@]}"; do
  [[ "$sample" == *kustomization.yaml ]] && continue
  grep -qE '^apiVersion:[[:space:]]*migraine\.gorangers\.dev/v1[[:space:]]*$' "$sample" \
    || fail "$sample must use apiVersion: migraine.gorangers.dev/v1"
  if grep -qE '^apiVersion:[[:space:]]*migraine\.gorangers\.dev/v1(alpha1|beta1)' "$sample"; then
    fail "$sample still uses a legacy alpha/beta apiVersion"
  fi
done

# 1b. Fenced ```yaml blocks containing a MigraineRelease must use v1.
check_yaml_blocks() {
  awk -v file="$1" '
    /^```yaml/ { in_yaml=1; block=""; start=NR; next }
    /^```/ && in_yaml {
      if (block ~ /kind:[[:space:]]*MigraineRelease/ && block !~ /apiVersion:[[:space:]]*migraine\.gorangers\.dev\/v1[[:space:]]*\n/) {
        printf "FAIL: %s:%d MigraineRelease YAML block does not use migraine.gorangers.dev/v1\n", file, start > "/dev/stderr"
        exit 1
      }
      in_yaml=0; next
    }
    in_yaml { block = block $0 "\n" }
  ' "$1"
}
for doc in "${DOCS[@]}"; do
  check_yaml_blocks "$doc"
done

# 2. `make <target>` commands in README/docs must exist as Makefile targets.
make_targets=$(awk -F: '/^[a-zA-Z0-9_.-]+:/ && $1 !~ /^\.(PHONY|DEFAULT_GOAL)/ { split($1, a, " "); for (i in a) print a[i] }' Makefile | sort -u)
check_make_cmds() {
  local doc=$1 cmd target
  while IFS= read -r cmd; do
    # Strip leading flags (e.g. `make -C dir target` is not used in docs).
    target=$(awk '{for (i=2; i<=NF; i++) { if ($i ~ /^[A-Z_]+=/) continue; if ($i ~ /^-/) continue; print $i; exit }}' <<<"$cmd")
    [[ -n "$target" ]] || continue
    grep -qxF "$target" <<<"$make_targets" \
      || fail "$doc references non-existent make target '$target'"
  done < <(grep -oE 'make[[:space:]]+[a-zA-Z0-9_.=-]+([[:space:]]+[A-Za-z0-9_.=-]+)*' "$doc" | sort -u || true)
}
for doc in "${DOCS[@]}"; do
  check_make_cmds "$doc"
done

# 3. Local paths referenced by `kubectl apply -f <path>` / `-k <path>`.
check_apply_paths() {
  local doc=$1 p
  while IFS= read -r p; do
    p=${p%)}; p=${p%\`}; p=${p%,}
    [[ "$p" == http* || "$p" == -* || "$p" == *\<* ]] && continue
    [[ -e "$p" ]] || fail "$doc runs kubectl apply on missing path '$p'"
  done < <(grep -oE 'kubectl apply -(f|k)[[:space:]]+[^[:space:]]+' "$doc" | awk '{print $NF}' || true)
}
for doc in "${DOCS[@]}"; do
  check_apply_paths "$doc"
done

# 4. Relative Markdown links must resolve on disk.
check_md_links() {
  local doc=$1 dir link path
  dir=$(dirname "$doc")
  while IFS= read -r link; do
    path=${link%%#*}
    [[ -z "$path" || "$path" == http* || "$path" == mailto:* ]] && continue
    [[ -e "$dir/$path" ]] || fail "$doc has broken relative link '$link'"
  done < <(grep -oE '\]\([^)]+\)' "$doc" | sed -E 's/^\]\(//; s/\)$//' | sort -u || true)
}
for doc in "${DOCS[@]}"; do
  check_md_links "$doc"
done

# 5. Every Ready-condition reason constant in the v1 API must be documented.
reasons=$(awk -F'"' '/^\tReason[A-Za-z]+[[:space:]]*=[[:space:]]*"/ {print $2}' api/v1/migrainerelease_types.go)
for reason in $reasons; do
  grep -qF "\`$reason\`" docs/guarantees.md \
    || fail "Reason '$reason' from api/v1/migrainerelease_types.go is not documented in docs/guarantees.md"
done

echo "docs and examples: OK"

#!/usr/bin/env bash
# Only opt out of heavy PR steps when every changed path is a regular doc or image.
set -euo pipefail
full() { echo docs_only=false; exit 0; }
[[ ${GITHUB_EVENT_NAME:-} == pull_request ]] || full
[[ ${BASE_SHA:-} =~ ^[0-9a-f]{40}$ && ${HEAD_SHA:-} =~ ^[0-9a-f]{40}$ ]] || full
changes=$(mktemp)
trap 'rm -f "$changes"' EXIT
# Disable rename detection to check both the removed and added paths. NUL
# delimiters preserve whitespace; a failed diff must never look like an empty PR.
git diff --raw -z --no-renames "$BASE_SHA...$HEAD_SHA" -- > "$changes" || full
[[ -s $changes ]] || full
while IFS= read -r -d '' meta; do
  IFS= read -r -d '' path || full
  [[ $meta =~ ^:(100644|000000)\ (100644|000000)\ [0-9a-f]+\ [0-9a-f]+\ [AMD]$ ]] || full
  case "$path" in
    README.md|README.ru.md|CHANGELOG.md|CONTRIBUTING.md|RELEASE.md|ROADMAP.md|SECURITY.md|docs/*.md) ;;
    static/images/*.svg|static/images/*.png|static/images/*.jpg|static/images/*.jpeg|static/images/*.webp) ;;
    *) full ;;
  esac
done < "$changes"
echo 'Documentation-only PR: skipping build and test steps in this job.' >&2
echo docs_only=true

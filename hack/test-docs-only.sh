#!/usr/bin/env bash
set -euo pipefail
script=$(realpath "$(dirname "$0")/docs-only.sh")
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"
git init -q
git config user.email test@example.invalid
git config user.name Test
mkdir -p docs static/images
touch main.go README.md
git add .
git commit -qm base
export BASE_SHA=$(git rev-parse HEAD) GITHUB_EVENT_NAME=pull_request
check() {
  git add -A
  git commit -qm fixture
  export HEAD_SHA=$(git rev-parse HEAD)
  actual=$(bash "$script")
  [[ $actual == "docs_only=$1" ]] || { echo "expected $1, got $actual"; exit 1; }
}
echo test > README.md
touch 'docs/user guide.md' static/images/logo.svg
check true
GITHUB_EVENT_NAME=push bash "$script" | grep -Fxq docs_only=false
BASE_SHA=bad bash "$script" | grep -Fxq docs_only=false
HEAD_SHA=$BASE_SHA bash "$script" | grep -Fxq docs_only=false
HEAD_SHA=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa bash "$script" 2>/dev/null | grep -Fxq docs_only=false
git mv main.go docs/old.md
check false
export BASE_SHA=$HEAD_SHA
touch docs/example.yaml
echo change >> README.md
check false
export BASE_SHA=$HEAD_SHA
ln -s ../README.md docs/link.md
check false
for file in go.mod go.sum .github/workflows/test.yml Dockerfile; do
  export BASE_SHA=$HEAD_SHA
  mkdir -p "$(dirname "$file")"
  touch "$file"
  check false
done
echo 'PASS: documentation-only CI selection'

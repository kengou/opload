#!/usr/bin/env bash
# Prints which macOS jobs the checked-out change needs, as lines like "app=true"
# for $GITHUB_OUTPUT. HEAD is the merge commit, so its first parent is the branch
# without the change. A file that is not listed here needs every job.
set -euo pipefail

all="command app bundle go swift"
needed=""
files=$(git diff --name-only --no-renames HEAD^1 HEAD)
while IFS= read -r file; do
  case $file in
  docs/development.md) jobs="command" ;; # a test reads it
  README.md | docs/* | SECURITY.md | renovate.json | .github/workflows/scorecard.yml) jobs="" ;;
  LICENSE) jobs="bundle" ;;
  CHANGELOG.md) jobs="app bundle" ;; # a test of the app reads it
  Makefile | .github/workflows/ci.yml) jobs="command app bundle" ;;
  .github/workflows/codeql.yml) jobs="go swift" ;;
  cli/testdata/wire/*) jobs="command app bundle go" ;; # the contract with the app
  cli/*) jobs="command bundle go" ;;
  app/*) jobs="app bundle swift" ;;
  *) jobs=$all ;;
  esac
  echo "$file: ${jobs:-none}" >&2
  needed+=" $jobs "
done <<<"$files"

for job in $all; do
  if [[ $needed == *" $job "* ]]; then echo "$job=true"; else echo "$job=false"; fi
done

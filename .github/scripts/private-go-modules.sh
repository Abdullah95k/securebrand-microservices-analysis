#!/usr/bin/env bash
# Lets the Go tool fetch github.com/abdullah95k/securebrand-microservices
# straight from GitHub with a read-only token, in case that repository is
# made private. Without GO_MODULES_TOKEN (the repository secret of the same
# name, unset on forks), modules come from the public Go proxy as before.
# The token is never printed.
set -euo pipefail
mod=github.com/abdullah95k/securebrand-microservices
if [ -z "${GO_MODULES_TOKEN:-}" ]; then
  echo "go modules: no GO_MODULES_TOKEN; ${mod} comes from the public Go proxy"
  exit 0
fi
git config --global "url.https://x-access-token:${GO_MODULES_TOKEN}@${mod}.insteadOf" "https://${mod}"
echo "GOPRIVATE=${mod}" >> "${GITHUB_ENV}"
echo "go modules: ${mod} fetched from GitHub with GO_MODULES_TOKEN"

#!/usr/bin/env bash
set -euo pipefail

BETTERLEAKS_VERSION="v2.0.3"
GOVULNCHECK_VERSION="v1.11.0"

echo "==> [AegisPay Codespace] Verifying Go toolchain..."
go version

echo "==> [AegisPay Codespace] Downloading and verifying Go modules (without mutating checkout)..."
go mod download
go mod verify
go mod tidy -diff

echo "==> [AegisPay Codespace] Installing pinned govulncheck (${GOVULNCHECK_VERSION})..."
go install "golang.org/x/vuln/cmd/govulncheck@${GOVULNCHECK_VERSION}"

echo "==> [AegisPay Codespace] Installing pinned Betterleaks (${BETTERLEAKS_VERSION})..."
go install "github.com/betterleaks/betterleaks/v2@${BETTERLEAKS_VERSION}"
betterleaks --version
betterleaks config check --config .betterleaks.toml

echo "==> [AegisPay Codespace] Activating local pre-commit hook..."
if [ -d ".git" ]; then
  chmod +x scripts/git-hooks/pre-commit
  git config core.hooksPath scripts/git-hooks
  echo "    Git core.hooksPath set to scripts/git-hooks"
else
  echo "    No .git directory yet; run 'make install-hooks' after 'git init'"
fi

echo "==> [AegisPay Codespace] Ready! Working tree clean; run 'make test' to verify."

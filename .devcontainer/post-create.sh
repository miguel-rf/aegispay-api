#!/usr/bin/env bash
set -euo pipefail

echo "==> [AegisPay Codespace] Verifying Go toolchain..."
go version

echo "==> [AegisPay Codespace] Tidying Go modules..."
go mod tidy

echo "==> [AegisPay Codespace] Installing govulncheck..."
go install golang.org/x/vuln/cmd/govulncheck@latest

echo "==> [AegisPay Codespace] Installing Betterleaks (secret scanner)..."
go install github.com/betterleaks/betterleaks/v2@latest 2>/dev/null \
  || go install github.com/betterleaks/betterleaks@latest \
  || echo "WARN: Betterleaks install skipped — check network/module path"

echo "==> [AegisPay Codespace] Installing local pre-commit hook..."
if [ -d ".git" ]; then
  chmod +x scripts/git-hooks/pre-commit
  git config core.hooksPath scripts/git-hooks
  echo "    Git core.hooksPath set to scripts/git-hooks"
else
  echo "    No .git directory yet; run 'make install-hooks' after 'git init'"
fi

echo "==> [AegisPay Codespace] Ready! Run 'make test' to verify everything passes with -race."

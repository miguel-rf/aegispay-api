.PHONY: help init-env install-hooks test test-postgres vulncheck build-cli dev-token reconcile docker-up docker-down docker-reset clean

help:
	@echo "AegisPay API - Comandos principales (Codespaces / Linux):"
	@echo "  make init-env        Genera .env atomico (0600) o valida que un .env previo tenga todas las claves"
	@echo "  make install-hooks   Activa el hook local pre-commit (Betterleaks v2 + go vet)"
	@echo "  make test            Ejecuta gofmt check, go vet y tests unitarios/concurrencia con -race"
	@echo "  make test-postgres   Ejecuta la suite ACID, RLS, grants de columna y E2E en PostgreSQL 17 aislado (puerto 5433)"
	@echo "  make vulncheck       Ejecuta govulncheck (reachability analysis de Go)"
	@echo "  make build-cli       Compila el binario distribuible bin/aegispay-cli"
	@echo "  make docker-up       Ejecuta migracion/seed admin + levanta aegispay-api como aegispay_app"
	@echo "  make dev-token       Emite un JWT de desarrollo (15m) mediante cmd/devtoken fuera del binario de produccion"
	@echo "  make reconcile       Ejecuta conciliacion snapshot consistente (--reconcile-only) contra PostgreSQL"
	@echo "  make docker-down     Detiene contenedores preservando el volumen PostgreSQL"
	@echo "  make docker-reset    Detiene contenedores y elimina el volumen local de PostgreSQL (-v)"

init-env:
	@set -eu; \
	if [ -f .env ]; then \
		missing=""; \
		for var in POSTGRES_ADMIN_PASSWORD POSTGRES_APP_PASSWORD AEGISPAY_JWT_SECRET; do \
			val="$$(grep -E "^$${var}=" .env | head -n 1 | cut -d= -f2- || true)"; \
			if [ -z "$$val" ]; then missing="$$missing $$var"; fi; \
		done; \
		if [ -n "$$missing" ]; then \
			echo "ERROR: existing .env is missing required non-empty keys:$$missing" >&2; \
			echo "Remove .env (and run 'make docker-reset' if upgrading from single-role schema) then re-run 'make init-env'." >&2; \
			exit 1; \
		fi; \
		chmod 600 .env; \
		echo ".env verified (all required keys present, mode 0600)." >&2; \
	else \
		umask 077; \
		admin_val="$$(openssl rand -hex 20)"; \
		app_val="$$(openssl rand -hex 20)"; \
		jwt_val="$$(openssl rand -hex 32)"; \
		tmp_env="$$(mktemp .env.tmp.XXXXXX)"; \
		trap 'rm -f "$$tmp_env"' EXIT; \
		printf '%s=%s\n' POSTGRES_ADMIN_PASSWORD "$$admin_val" >> "$$tmp_env"; \
		printf '%s=%s\n' POSTGRES_APP_PASSWORD "$$app_val" >> "$$tmp_env"; \
		printf '%s=%s\n' AEGISPAY_JWT_SECRET "$$jwt_val" >> "$$tmp_env"; \
		mv -f "$$tmp_env" .env; \
		trap - EXIT; \
		echo "Generated .env atomically with mode 0600 (ignored by Git and Docker)." >&2; \
	fi

install-hooks:
	chmod +x scripts/git-hooks/pre-commit
	git config core.hooksPath scripts/git-hooks
	@echo "Betterleaks v2 + go vet pre-commit hook enabled."

test:
	@unformatted="$$(gofmt -l .)"; if [ -n "$$unformatted" ]; then echo "Unformatted Go files:"; echo "$$unformatted"; exit 1; fi
	go vet ./...
	go test -race -count=1 -v ./...

test-postgres:
	@set -eu; \
	test_val="$$(openssl rand -hex 20)"; \
	cleanup() { POSTGRES_TEST_PASSWORD="$$test_val" docker compose -f docker-compose.test.yml down -v >/dev/null 2>&1 || true; }; \
	trap cleanup EXIT; \
	POSTGRES_TEST_PASSWORD="$$test_val" docker compose -f docker-compose.test.yml up -d --wait --wait-timeout 60 postgres_test; \
	test_url="postgres://aegispay_test_admin:$${test_val}@127.0.0.1:5433/aegispay_test?sslmode=disable"; \
	AEGISPAY_TEST_DATABASE_URL="$$test_url" go test -race -count=1 -v ./internal/ledger -run TestPostgresStoreContract; \
	AEGISPAY_TEST_DATABASE_URL="$$test_url" go test -race -count=1 -v ./pkg/sdk -run TestSDKToPostgresEndToEnd

vulncheck:
	govulncheck ./...

build-cli:
	mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.Version=0.2.0-dev" -o bin/aegispay-cli ./cmd/aegispay-cli
	@echo "Built bin/aegispay-cli"

docker-up: init-env
	docker compose up --build -d
	@echo "Waiting for /readyz..."
	@for i in $$(seq 1 30); do \
		if curl -fsS http://127.0.0.1:8080/readyz >/dev/null 2>&1; then \
			echo "aegispay-api is ready at http://127.0.0.1:8080"; \
			exit 0; \
		fi; \
		sleep 1; \
	done; \
	echo "ERROR: aegispay-api did not become ready within 30s" >&2; exit 1

dev-token: init-env
	@set -a && . ./.env && set +a && \
		go run ./cmd/devtoken -merchant merchant-demo-alpha -ttl 15m

reconcile: init-env
	docker compose run --rm --no-deps api --reconcile-only

docker-down:
	docker compose down

docker-reset:
	docker compose down -v

clean:
	rm -rf bin/

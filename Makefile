.PHONY: help init-env install-hooks test test-postgres vulncheck build-cli dev-token docker-up docker-down docker-reset clean

help:
	@echo "AegisPay API - Comandos principales (Codespaces / Linux):"
	@echo "  make init-env        Genera .env local con secretos aleatorios (sin imprimir tokens en logs)"
	@echo "  make install-hooks   Activa el hook local pre-commit (Betterleaks v2 + go vet)"
	@echo "  make test            Ejecuta gofmt check, go vet y tests unitarios/concurrencia con -race"
	@echo "  make test-postgres   Ejecuta la suite ACID, roles minimos y E2E contra PostgreSQL 17 real"
	@echo "  make vulncheck       Ejecuta govulncheck (reachability analysis de Go)"
	@echo "  make build-cli       Compila el binario distribuible bin/aegispay-cli"
	@echo "  make docker-up       Ejecuta migracion + levanta aegispay-api con rol minimo aegispay_app"
	@echo "  make dev-token       Emite un JWT de desarrollo (15m) a stdout fuera de los logs del servidor"
	@echo "  make docker-down     Detiene contenedores preservando el volumen PostgreSQL"
	@echo "  make docker-reset    Detiene contenedores y elimina el volumen local de PostgreSQL (-v)"

init-env:
	@if [ -f .env ]; then \
		echo ".env already exists — remove it first if you want to regenerate secrets."; \
	else \
		{ \
			printf '%s=%s\n' POSTGRES_ADMIN_PASSWORD "$$(openssl rand -hex 20)"; \
			printf '%s=%s\n' POSTGRES_APP_PASSWORD "$$(openssl rand -hex 20)"; \
			printf '%s=%s\n' AEGISPAY_JWT_SECRET "$$(openssl rand -hex 32)"; \
		} > .env; \
		chmod 600 .env; \
		echo "Generated .env with random local development credentials (ignored by Git and Docker)."; \
	fi

install-hooks:
	chmod +x scripts/git-hooks/pre-commit
	git config core.hooksPath scripts/git-hooks
	@echo "Betterleaks v2 + go vet pre-commit hook enabled."

test:
	@unformatted="$$(gofmt -l .)"; if [ -n "$$unformatted" ]; then echo "Unformatted Go files:"; echo "$$unformatted"; exit 1; fi
	go vet ./...
	go test -race -count=1 -v ./...

test-postgres: init-env
	docker compose up -d --wait --wait-timeout 60 postgres
	@set -a && . ./.env && set +a && \
		AEGISPAY_TEST_DATABASE_URL="postgres://aegispay_admin:$${POSTGRES_ADMIN_PASSWORD}@127.0.0.1:5432/aegispay?sslmode=disable" \
		go test -race -count=1 -v ./internal/ledger -run TestPostgresStoreContract && \
		AEGISPAY_TEST_DATABASE_URL="postgres://aegispay_admin:$${POSTGRES_ADMIN_PASSWORD}@127.0.0.1:5432/aegispay?sslmode=disable" \
		go test -race -count=1 -v ./pkg/sdk -run TestSDKToPostgresEndToEnd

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

dev-token:
	@set -a && . ./.env && set +a && \
		docker compose run --rm --no-deps api --issue-dev-token merchant-demo-alpha

docker-down:
	docker compose down

docker-reset:
	docker compose down -v

clean:
	rm -rf bin/

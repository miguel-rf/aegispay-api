.PHONY: help init-env install-hooks test test-postgres vulncheck build-cli docker-up docker-down clean

help:
	@echo "AegisPay API - Comandos principales (Codespaces / Linux):"
	@echo "  make init-env        Genera .env local con secretos aleatorios fuertes (fuera de Git)"
	@echo "  make install-hooks   Activa el hook local pre-commit con Betterleaks"
	@echo "  make test            Ejecuta go vet + tests unitarios y concurrencia con -race"
	@echo "  make test-postgres   Ejecuta la suite ACID/concurrencia contra PostgreSQL real (Docker)"
	@echo "  make vulncheck       Ejecuta govulncheck (reachability analysis de Go)"
	@echo "  make build-cli       Compila el binario distribuible bin/aegispay-cli"
	@echo "  make docker-up       Levanta PostgreSQL + aegispay-api endurecida en Docker Compose"
	@echo "  make docker-down     Detiene y elimina los contenedores locales"

init-env:
	@if [ -f .env ]; then \
		echo ".env already exists — remove it first if you want to regenerate secrets."; \
	else \
		printf "POSTGRES_PASSWORD=%s\nAEGISPAY_JWT_SECRET=%s\nAEGISPAY_DEV_PRINT_DEMO_TOKEN=true\n" \
			"$$(openssl rand -hex 20)" "$$(openssl rand -hex 32)" > .env; \
		chmod 600 .env; \
		echo "Generated .env with random local development credentials (ignored by Git)."; \
	fi

install-hooks:
	chmod +x scripts/git-hooks/pre-commit
	git config core.hooksPath scripts/git-hooks
	@echo "Betterleaks pre-commit hook enabled."

test:
	go vet ./...
	go test -race -count=1 -v ./...

test-postgres: init-env
	docker compose up -d postgres
	@echo "Waiting for PostgreSQL readiness..."
	@until docker compose exec -T postgres pg_isready -U aegispay -d aegispay >/dev/null 2>&1; do sleep 1; done
	@set -a && . ./.env && set +a && \
		AEGISPAY_TEST_DATABASE_URL="postgres://aegispay:$${POSTGRES_PASSWORD}@127.0.0.1:5432/aegispay?sslmode=disable" \
		go test -race -count=1 -v ./internal/ledger -run TestPostgresStoreContract

vulncheck:
	govulncheck ./...

build-cli:
	mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.Version=0.1.0-dev" -o bin/aegispay-cli ./cmd/aegispay-cli
	@echo "Built bin/aegispay-cli"

docker-up: init-env
	docker compose up --build -d

docker-down:
	docker compose down -v

clean:
	rm -rf bin/

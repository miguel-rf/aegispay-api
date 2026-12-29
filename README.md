# aegispay-api (Repo 1 del Ecosistema DevSecOps AegisPay)

Microservicio fintech en **Go** + **PostgreSQL** (`cmd/api`) y cliente/SDK distribuible para comercios (`cmd/aegispay-cli` + `pkg/sdk`). Opera exclusivamente con dinero ficticio y datos sintéticos.

## Propiedades de seguridad y diseño financiero implementadas

* **Idempotencia estricta (`Idempotency-Key`):** reintentos concurrentes o tras fallo de red producen exactamente un único cobro; reutilizar una clave con parámetros distintos devuelve `409 Conflict`.
* **Ledger de doble partida ACID:** importes en enteros `int64` (`amount_cents`), bloqueo determinista `FOR UPDATE` contra deadlocks, `pg_advisory_xact_lock` contra carreras de idempotencia e invariante verificable `SUM(signed_amount_cents) = 0`.
* **Anti-BOLA / IDOR (OWASP API1:2023):** la identidad `merchant_id` se extrae exclusivamente de un JWT HS256 validado estrictamente; cualquier acceso cruzado entre comercios devuelve `404 Not Found`.
* **Auditoría append-only (`audit_events`):** trazabilidad de operaciones para no repudio y cumplimiento DORA.
* **Hardening de contenedor:** compilación estática sin CGO en **`gcr.io/distroless/static-debian12:nonroot`** (sin `sh`, sin `curl`, usuario UID `65532`, `read_only: true`, `cap_drop: ALL`).
* **Prevención local de secretos:** hook `pre-commit` con **Betterleaks** + [runbook de revocación](docs/runbooks/secret-leak-revocation.md).
* **Entorno reproducible 0 instalaciones:** listo para abrir en **GitHub Codespaces** mediante [`.devcontainer/devcontainer.json`](.devcontainer/devcontainer.json).

---

## Arranque en 3 minutos en GitHub Codespaces (sin instalar nada en tu PC)

1. En este repositorio de GitHub, pulsa **`<> Code` → `Codespaces` → `Create codespace on main`**.
2. Espera ~1–2 minutos a que termine `.devcontainer/post-create.sh` (instala Go, `govulncheck`, Betterleaks, `go mod tidy` y el hook `pre-commit`).
3. En la terminal de Codespaces ejecuta:

```bash
# 1) Ejecutar go vet + toda la suite unitaria y de concurrencia con detector de carreras (-race)
make test

# 2) Ejecutar la misma suite de concurrencia/idempotencia/BOLA contra PostgreSQL real
make test-postgres

# 3) Analizar alcanzabilidad de vulnerabilidades en Go
make vulncheck

# 4) Levantar PostgreSQL + API endurecida en contenedor distroless y probar con la CLI
make docker-up
make build-cli
./bin/aegispay-cli health

# 5) Detener entorno y recordar borrar el Codespace tras hacer git push
make docker-down
```

> **Repositorio del Hub central:** Consulta la arquitectura completa, el Threat Model STRIDE y los ADRs en [`miguel-rf/aegispay-devsecops-hub`](https://github.com/miguel-rf/aegispay-devsecops-hub).

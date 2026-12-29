# aegispay-api (Repo 1 del Ecosistema DevSecOps AegisPay)

Microservicio fintech en **Go** + **PostgreSQL** (`cmd/api`) y cliente/SDK distribuible para comercios (`cmd/aegispay-cli` + `pkg/sdk`). Opera exclusivamente con dinero ficticio y datos sintéticos.

## Propiedades de seguridad y diseño financiero implementadas

* **Contrato estricto de cuentas v1:** tanto `source_account_id` como `destination_account_id` deben pertenecer al `merchant_id` del JWT autenticado. `SYSTEM` está reservado; cualquier cuenta ajena, de tesorería (`SYSTEM_TREASURY`) o inexistente devuelve el mismo `404 Not Found`. Reforzado simultáneamente en consulta `FOR UPDATE` filtrada por comercio y con **claves ajenas compuestas** en PostgreSQL (`(account_id, merchant_id)`).
* **Idempotencia estricta (`Idempotency-Key`):** obligatoria en API, SDK y CLI (`--idempotency-key`); reintentos concurrentes o tras pérdida de respuesta producen un único cobro; reutilizar clave con parámetros distintos devuelve `409 Conflict`.
* **Ledger ACID de doble partida + conciliación real:** importes en enteros `int64` (`amount_cents`), `lock_timeout` (3 s) y `statement_timeout` (5 s), trigger diferido por `(transaction_id, currency)` y conciliación completa (`ReconcileLedger`: asientos, pagos y saldos materializados).
* **Separación de roles PostgreSQL:** el contenedor one-shot `migrate` corre como `aegispay_admin` y aprovisiona el rol mínimo **`aegispay_app`** (`NOSUPERUSER`, sin `UPDATE`/`DELETE`/`TRUNCATE` sobre `payments`, `ledger_entries` ni `audit_events`).
* **Logging de seguridad y paginación:** registro estructurado en `slog` de `401`, accesos `404` cruzados/denegados y conflictos `409` sin exponer tokens; paginación acotada en `GET /v1/audit-events`.
* **Hardening de contenedor y transporte:** compilación estática sin CGO en **`gcr.io/distroless/static-debian13:nonroot`** con `.dockerignore` (`.env` nunca entra al contexto Docker); el SDK exige `https://` salvo en loopback (`localhost`/`127.0.0.1`/`::1`) y la CLI no acepta tokens en argumentos de proceso.
* **Prevención local de secretos:** hook único `scripts/git-hooks/pre-commit` con **Betterleaks v2.0.3** (distinguiendo código `1` secreto vs. código `2` error de configuración) + `go vet` + [runbook de revocación](docs/runbooks/secret-leak-revocation.md).

---

## Arranque en GitHub Codespaces (sin instalar nada en tu PC)

1. En este repositorio de GitHub, pulsa **`<> Code` → `Codespaces` → `Create codespace on main`**.
2. Espera a que `.devcontainer/post-create.sh` verifique módulos (`go mod verify`, `go mod tidy -diff`), instale versiones fijadas de `govulncheck` y `betterleaks v2.0.3`, valide `.betterleaks.toml` y active el hook local.
3. En la terminal de Codespaces ejecuta:

```bash
# 1) Formato, go vet y tests unitarios/concurrencia con -race
make test

# 2) Suite ACID, claves compuestas, rol minimo aegispay_app y E2E contra PostgreSQL 17
make test-postgres

# 3) Análisis de alcanzabilidad en Go
make vulncheck

# 4) Ejecutar migración + levantar API endurecida y comprobar /readyz
make docker-up
make build-cli
./bin/aegispay-cli ready

# 5) Emitir un token de desarrollo (15 min) fuera de los logs del servidor y operar con la CLI
export AEGISPAY_TOKEN="$(make -s dev-token)"
./bin/aegispay-cli accounts

# 6) Parar preservando datos (o make docker-reset para borrar el volumen)
make docker-down
```

> **Repositorio del Hub central:** Consulta la arquitectura completa, el Threat Model STRIDE y los ADRs en [`miguel-rf/aegispay-devsecops-hub`](https://github.com/miguel-rf/aegispay-devsecops-hub).

# aegispay-api (Repo 1 del Ecosistema DevSecOps AegisPay)

Microservicio fintech en **Go** + **PostgreSQL 17** (`cmd/api`) y cliente/SDK distribuible para comercios (`cmd/aegispay-cli` + `pkg/sdk`). Opera exclusivamente con dinero ficticio y datos sintéticos.

## Propiedades de seguridad y diseño financiero implementadas

* **Contrato estricto de cuentas v1:** tanto `source_account_id` como `destination_account_id` deben pertenecer al `merchant_id` del JWT autenticado. `SYSTEM` está reservado; cualquier cuenta ajena, de tesorería (`SYSTEM_TREASURY`) o inexistente devuelve el mismo `404 Not Found`. Reforzado simultáneamente en consulta `FOR UPDATE` filtrada por comercio y con **claves ajenas compuestas** en PostgreSQL (`(account_id, merchant_id)` y `(account_id, currency)`).
* **Idempotencia estricta y recuperación ante resultados inciertos:** `Idempotency-Key` obligatoria en API, SDK y CLI (`--idempotency-key`); reintentos concurrentes o tras pérdida de respuesta producen un único cobro; reutilizar clave con parámetros distintos devuelve `409 Conflict`. La CLI devuelve **`exit 3`** ante `5xx`/`408`/`429`/corte de red o respuesta truncada indicando que el estado es incierto y debe reintentarse con la misma clave.
* **Ledger ACID de doble partida + migraciones versionadas + conciliación snapshot:** importes en enteros `int64` (`amount_cents`), `lock_timeout` (3 s), `statement_timeout` (5 s), tabla `schema_migrations` (`001_init`, `002_hardening`), tabla `funding_transactions` para fondeo administrativo, trigger diferido con `ERRCODE = 'P0002'` sobre `INSERT`/`UPDATE`/`DELETE` por `(transaction_id, currency)` y conciliación de 6 invariantes en transacción `REPEATABLE READ READ ONLY` (`--reconcile-only`).
* **Separación de roles PostgreSQL + grants de columna + RLS:** el contenedor one-shot `migrate` corre como `aegispay_admin` (sin requerir `NOSUPERUSER` en `ALTER ROLE`, compatible con Azure PostgreSQL Flexible Server), ejecuta migraciones y seed opcional (`--seed-demo`), y aprovisiona el rol mínimo **`aegispay_app`** con `UPDATE (balance_cents)` acotado a columna en `accounts`, **Row-Level Security (RLS)** que bloquea ediciones sobre `SYSTEM_TREASURY` y asientos `ledger_entries` sin pago coincidente, y prohibición total de `UPDATE`/`DELETE`/`TRUNCATE` sobre `payments`, `ledger_entries`, `audit_events` y `funding_transactions`.
* **Equidad y control de abuso HTTP + seguridad de cliente:** límite de concurrencia por comercio aplicado en el middleware `requireAuth` sobre **todos los endpoints autenticados (lecturas y escrituras)** (`429 Too Many Requests` + `Retry-After` sin afectar a otros comercios ni a `/readyz`), traducción de bloqueos/timeouts PostgreSQL (`55P03`/`57014`/`53300`) a `503 Retry-After`, rechazo de caracteres de control ASCII (incluido `\u0000`) y `limit > 200` (`400 Bad Request`). El SDK exige `https://` salvo loopback, bloquea redirecciones HTTP (sin filtrar el header `Authorization` ni mutar el `http.Client` del llamador) y rechaza respuestas `200` incompletas.
* **Hardening de contenedor y separación dev/prod:** compilación estática sin CGO en **`gcr.io/distroless/static-debian13:nonroot`**; el emisor de JWTs de desarrollo vive fuera del binario de producción en `cmd/devtoken`.
* **Prevención local y en CI de secretos:** hook único `scripts/git-hooks/pre-commit` con **Betterleaks v2.0.3** + `go vet` y [runbook de revocación](docs/runbooks/secret-leak-revocation.md). Códigos diferenciados: Betterleaks devuelve `10` (hallazgo) / `1` (error), y el wrapper `pre-commit` traduce a **`1`** (secreto bloqueado) / **`2`** (error de configuración o ejecución, *fail-closed*). En CI se escanea el árbol completo, el rango completo de commits (`betterleaks git --revision`) y se auto-prueba el propio hook `pre-commit`.

---

## Arranque en GitHub Codespaces (sin instalar nada en tu PC)

1. En este repositorio de GitHub, pulsa **`<> Code` → `Codespaces` → `Create codespace on main`**.
2. Espera a que `.devcontainer/post-create.sh` verifique módulos (`go mod verify`, `go mod tidy -diff`), instale versiones fijadas de `govulncheck` y `betterleaks v2.0.3`, valide `.betterleaks.toml` y active el hook local.
3. En la terminal de Codespaces ejecuta:

```bash
# 1) Formato, go vet y tests unitarios/concurrencia/CLI con -race
make test

# 2) Suite ACID, migraciones, RLS, grants de columna y E2E en PostgreSQL 17 aislado (puerto 5433, tmpfs)
make test-postgres

# 3) Análisis de alcanzabilidad en Go
make vulncheck

# 4) Ejecutar migración + seed admin + levantar API endurecida (aegispay_app) y comprobar /readyz
make docker-up
make build-cli
./bin/aegispay-cli ready

# 5) Emitir un token de desarrollo (15 min) con cmd/devtoken y operar con la CLI
export AEGISPAY_TOKEN="$(make -s dev-token)"
./bin/aegispay-cli accounts

# 6) Ejecutar conciliación completa del ledger contra PostgreSQL
make reconcile

# 7) Parar preservando datos (o make docker-reset para borrar el volumen)
make docker-down
```

> **Repositorio del Hub central:** Consulta la arquitectura completa, el Threat Model STRIDE y los ADRs en [`miguel-rf/aegispay-devsecops-hub`](https://github.com/miguel-rf/aegispay-devsecops-hub).

# Runbook: Respuesta ante Fuga de Secretos en Git

**Objetivo:** Establecer el procedimiento obligatorio cuando Betterleaks (en local o CI) o una alerta externa detecta una credencial, clave privada o token en un repositorio de AegisPay.

> **Regla innegociable:** Una credencial que llega a un `git push` (especialmente en un repositorio público) debe considerarse **comprometida en segundos**. **Revocar y rotar va siempre ANTES que limpiar el historial Git.**

---

## 1. Contención inmediata (< 15 minutos)

1. **Identificar el tipo de secreto filtrado:**
   * Token/secreto de Microsoft Entra ID / Azure → Ir a *Entra ID → App registrations / Federated credentials* o revocar sesiones activas.
   * Clave de firma JWT (`AEGISPAY_JWT_SECRET`) → Generar nueva clave criptográfica (mínimo 32 bytes aleatorios), actualizar en **Azure Key Vault / OpenBao** y reiniciar pods para invalidar tokens previos.
   * Credencial PostgreSQL → Revocar lease en **Vault/OpenBao** (`vault lease revoke`) o rotar contraseña del rol en PostgreSQL.
   * Clave privada de GitHub App → Revocar en *Settings → Developer settings → GitHub Apps* y emitir una nueva.
2. **Revocar y rotar primero** (no esperar a limpiar Git).

---

## 2. Investigación de abuso (Auditoría)

1. Comprobar logs de acceso desde el timestamp del commit hasta el timestamp de revocación:
   * **Azure:** *Entra ID Sign-in logs* y *Azure Activity Log*.
   * **AegisPay:** tabla `audit_events` en PostgreSQL y logs estructurados en Loki/Grafana.
   * **GitHub:** *Audit Log* de organización / cuenta.
2. Si existe evidencia de uso no autorizado sobre el servicio de pagos, abrir evaluación formal mediante `aegispay-sec-engine assess` para determinar si aplica notificación **DORA** (4 h desde clasificación / tope 24 h desde detección).

---

## 3. Limpieza del historial Git (solo tras rotar)

1. Reescribir el historial para retirar el archivo o cadena comprometida usando `git filter-repo` (evitar el antiguo `git filter-branch`):
   ```bash
   git filter-repo --replace-text expressions.txt
   git push --force --all
   git push --force --tags
   ```
2. Recordar que en GitHub los commits huérfanos pueden seguir cacheados temporalmente en PRs o forks: por eso **la revocación del paso 1 es lo único que elimina el riesgo real**.

---

## 4. Prevención de recurrencia

1. Verificar que el desarrollador tiene activo el hook local (`make install-hooks`).
2. Si el patrón filtrado no fue detectado por la regla por defecto de Betterleaks, añadir una regla personalizada en `.betterleaks.toml` y en Repo 2 (`aegispay-golden-pipelines`).

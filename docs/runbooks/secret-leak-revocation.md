# Runbook: Respuesta ante Fuga de Secretos en Git

**Objetivo:** Establecer el procedimiento operativo cuando Betterleaks (en local o CI) o una alerta externa detecta una credencial, clave privada o token en un repositorio de AegisPay.

> **Regla innegociable:** Una credencial que llega a un `git push` (especialmente en un repositorio público) debe considerarse **comprometida de inmediato**. **Revocar y rotar va siempre ANTES de valorar cualquier limpieza del historial Git.**

---

## 0. Prerrequisito operativo (entorno regulado real)

* Antes de entrar en operación real como entidad de pago supervisada en España, la entidad debe disponer de **alta previa activa en el servicio PIR (Portal de Incidentes y Riesgos)** de la Sede Electrónica del Banco de España para poder cursar notificaciones DORA dentro de plazo (y credenciales válidas en la Plataforma Única de Notificación CRA para `aegispay-cli` / `pkg/sdk`).

---

## 1. Registro inicial y responsables (< 15 minutos)

* **Responsable en laboratorio:** mantenedor del repositorio (suplente: N/A en proyecto individual; en producción, guardia de SecOps / SRE).
* **Registrar desde el primer conocimiento (dos marcas temporales separadas):**
  1. `T_aware` (UTC): instante exacto de primer conocimiento de la exposición.
  2. `T_classified` (UTC): instante en que se clasifica formalmente si el incidente es grave conforme a los criterios aplicables.

---

## 2. Contención inmediata (< 15 minutos)

1. **Identificar y revocar/rotar el secreto primero:**
   * Credencial / federación de Microsoft Entra ID / Azure → revocar en *Entra ID → App registrations* y revisar sesiones activas.
   * Clave de firma JWT (`AEGISPAY_JWT_SECRET`) → generar nueva clave criptográfica (mínimo 32 bytes aleatorios), actualizar el almacén de secretos y reiniciar pods para invalidar tokens previos.
   * Credencial PostgreSQL (`aegispay_app` / `aegispay_admin`) → rotar contraseña o revocar lease en **Vault/OpenBao** (`vault lease revoke`).
   * Clave privada de GitHub App → revocar en *Settings → Developer settings → GitHub Apps* y emitir una nueva.

---

## 3. Investigación de abuso y evaluación regulatoria (ruta manual hasta Semana 13)

1. Comprobar logs de acceso desde el timestamp del commit hasta el timestamp de revocación:
   * **Azure:** *Entra ID Sign-in logs* y *Azure Activity Log*.
   * **AegisPay:** logs estructurados (`security.auth_failed`, `security.access_not_found_or_denied`, `security.idempotency_conflict`, `security.rate_limited`) y tabla `audit_events` en PostgreSQL.
   * **GitHub:** *Audit Log* de cuenta / organización.
2. **Evaluación manual de obligaciones (mientras `aegispay-sec-engine assess` permanece planificado):**
   * Aplicar los criterios de clasificación de incidente grave del [Reglamento Delegado (UE) 2024/1772](https://eur-lex.europa.eu/legal-content/ES/TXT/PDF/?uri=OJ%3AL_202401772#page=7) y los plazos documentados en [ADR-001](https://github.com/miguel-rf/aegispay-devsecops-hub/blob/main/docs/adr/ADR-001-regulatory-scope-dora-cra-nis2-ens.md):
     * **Notificación inicial DORA (vía PIR del Banco de España):** dentro de las **4 horas** desde la clasificación como incidente grave y **sin superar 24 horas** desde el primer conocimiento (con la excepción legal de 4 horas desde clasificación si dicha clasificación se produce pasadas las primeras 24 horas, y las reglas de fin de semana/festivo de los apdos. 5.4–5.6 del Reg. Delegado 2025/301 cuando apliquen).
     * **Informe intermedio:** en **72 horas** desde la notificación inicial.
     * **Informe final:** en **1 mes** desde el último informe intermedio aplicable.
     * **Comunicación a clientes (DORA Art. 19.3):** evaluar sin demora si el incidente afecta a los intereses financieros de los comercios/clientes; en caso afirmativo, comunicarles el incidente y las medidas de mitigación adoptadas sin demora indebida.

---

## 4. Limpieza del historial Git (valoración separada, nunca rutina ciega)

> **Advertencia:** Reescribir historial y ejecutar `git push --force` sobre todas las ramas y etiquetas rompe clones locales, firmas/referencias de commits y trazabilidad si no se coordina.

1. Evaluar por separado si el secreto expuesto justifica reescribir historial (tras haber confirmado la revocación completa del paso 2).
2. Si se aprueba la reescritura: acordar ventana de congelación, respaldar referencias (`git bundle`), limpiar únicamente los commits/rutas afectados con `git filter-repo` siguiendo la [guía oficial de GitHub](https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/removing-sensitive-data-from-a-repository), y solicitar a soporte de GitHub el purgado de cachés si procede.
3. Recordar que en repositorios públicos los bots clonan en segundos: **solo la revocación del paso 2 elimina el riesgo real**.

---

## 5. Prevención de recurrencia

1. Verificar que el desarrollador tiene activo el hook único (`make install-hooks`) y `betterleaks config check --config .betterleaks.toml` devuelve `0`.
2. Si el patrón filtrado escapó a las reglas por defecto de Betterleaks v2, añadir una regla personalizada con sus `[[rules.tests]]` en `.betterleaks.toml`.

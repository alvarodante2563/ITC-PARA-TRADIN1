# Despliegue y operación — OTC Predictor

Runbook para mantener el predictor activo 24 h en la PC local.

## Arquitectura (resumen)

- **Collector**: se suscribe a Deriv por WebSocket en lotes de 3 mercados, con
  reconexión y backoff. Cada tick se guarda en memoria (buffer de 50.000 por
  mercado), se encola para SQLite y notifica al tracker.
- **Persistencia (SQLite WAL)**: `data/otc-predictor.db`.
  - Ticks crudos: retención 48 h (~250 MB para 19 mercados).
  - Velas agregadas (5s/10s/30s y 1m/2m/5m): retención 120 días.
  - Resultados de trades: 365 días. Pendientes abiertos: se recuperan al reiniciar.
- **Tracker**: resolución **por ticks** (no por reloj): entrada en el primer
  tick ≥ cierre de la vela; salida en el primer tick ≥ entrada + duración;
  UP compra al ask y cierra al bid, DOWN al revés; P/L con stake y payout
  configurados (payout real de Deriv cuando está disponible).
- **Motor**: predicciones con indicadores validados; el backtest usa la misma
  semántica de ejecución (test de paridad incluido).
- **API**: Fiber con timeouts, rate limit por IP, sondas `/live` y `/ready`,
  métricas en `/api/metrics`. Escucha solo en `127.0.0.1`.

## Instalación del servicio (una sola vez)

```powershell
cd C:\Users\AUDITORIA\otc-predictor
powershell -ExecutionPolicy Bypass -File scripts\install-startup.ps1
```

Este script (sin permisos de administrador):
1. Compila `bin\otc-predictor.exe` si no existe.
2. Instala un lanzador oculto en la carpeta **Inicio** de Windows
   (`%APPDATA%\Microsoft\Windows\Start Menu\Programs\Startup\otc-predictor-launcher.vbs`)
   que ejecuta el watchdog al iniciar sesión.
3. Arranca el watchdog inmediatamente.

El watchdog (`scripts\run-otc-predictor.ps1`) mantiene el exe vivo y se niega
a arrancar una segunda instancia (comprobando el puerto 8080).

**Alternativa con administrador** (arranca también sin iniciar sesión):
`scripts\install-task.ps1` registra una tarea de Windows con disparadores
al inicio y al logon. En cuentas sin derechos de administrador falla con
"Acceso denegado"; usa entonces el método de la carpeta Inicio.

Para desinstalar el método Inicio: borra el `.vbs` de la carpeta Inicio y
detén `otc-predictor.exe`.

La app escribe sus logs en `logs\otc-predictor.log` (rotación a 10 MB, 5 copias).

## Operación diaria

| Acción | Comando |
|---|---|
| Salud | `curl http://127.0.0.1:8080/api/health` |
| Métricas | `curl http://127.0.0.1:8080/api/metrics` |
| Listo | `curl http://127.0.0.1:8080/ready` |
| Dashboard | http://127.0.0.1:8080/ |
| Parar | `powershell -File scripts\uninstall-task.ps1` (o `Stop-ScheduledTask -TaskName OTCPredictor`) |
| Arrancar | `Start-ScheduledTask -TaskName OTCPredictor` |
| Tests/CI | `powershell -File scripts\ci.ps1` |

## Qué esperar tras un reinicio

El historial se restaura desde SQLite en segundos (ticks de hasta 48 h). Lo que
**no** se conserva son métricas de sesión. Calentamientos mínimos tras un
arranque en frío (sin DB):

- Sintéticos 60 s: ~2 min para predecir; ~6 min para backtest.
- Forex 900 s: ~20 min; backtest ~1 h.
- Forex 1800 s: ~50 min; backtest ~2 h.
- Forex 3600 s: ~2,5 h; backtest ~5 h (y su ventana completa de evaluación
  requiere ~4,4 días de velas de 5 min; con la retención actual se evalúa una
  ventana parcial reciente).

## Honestidad de los datos (importante)

- El win rate solo es concluyente con ≥ 30 trades; la API marca el resto con
  aviso e incluye intervalo de confianza Wilson (95 %).
- El backtest incluye **línea base** (siempre-UP / siempre-DOWN sobre las
  mismas velas). Si la estrategia no supera a la línea base, no aporta valor.
- El payout se obtiene de la API de propuestas de Deriv; si falla, se usa el
  valor de config y la respuesta lo marca (`payout_source`).
- Break-even con payout 0.85 = 54,05 %. Un win rate por debajo de eso pierde
  dinero neto. **El sistema actual no ha demostrado ventaja estadística**;
  trátalo como experimental hasta validación fuera de muestra.
- Los timestamps del feed pueden ir por detrás del reloj local; toda la lógica
  usa el epoch del tick (tiempo de evento), nunca el reloj local.

## Seguridad

- La API escucha solo en localhost. Si la expones, pon delante un reverse
  proxy con TLS y autenticación, y activa `enable_cors` solo si es necesario.
- Rate limit de 300 peticiones/min por IP en `/api/*`.
- Sin secretos en el repositorio; `config.yaml` no contiene credenciales.

## Backup

La DB es un archivo; cópialo en caliente (puedes copiarlo mientras la app
escribe, WAL lo permite):

```powershell
Copy-Item data\otc-predictor.db data\backup\otc-predictor-$(Get-Date -Format yyyyMMdd-HHmm).db
```

Para podar backups antiguos: eliminar los de más de 7 días.

## Solución de problemas

| Síntoma | Diagnóstico |
|---|---|
| `/ready` devuelve 503 | Collector sin ticks frescos: revisa `logs\otc-predictor.log` y conexión a Deriv. |
| Mercados `stale` en el dashboard | Sin ticks > 150 s: reconexión en curso o mercado cerrado (forex fin de semana). |
| Backtest "Datos insuficientes" | Falta histórico para el warm-up (ver tiempos de calentamiento arriba). |
| Payout `config_fallback` | La API de propuestas no respondió; revisa conectividad o usa el valor asumido. |
| Disco llenándose | Revisa `persist_ticks_hours`; reduce a 24 h si es necesario. |
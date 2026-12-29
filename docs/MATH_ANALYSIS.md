# OTC Predictor — Análisis interno de las fórmulas matemáticas

> Referencia completa de todas las fórmulas y cálculos que aplica el programa.
> Objetivo: servir de base para un **skill de análisis de datos**.
> Verificado contra el código el 2026-12-24. Las fórmulas de indicadores fueron
> contrastadas además con una implementación independiente (coincidencia bit a bit).

---

## 0. Cómo leer este documento

Cada sección indica: **dónde vive la fórmula** (archivo), **la fórmula exacta**,
**sus parámetros** y **cómo interpretar el resultado**. Las fórmulas están
expresadas en notación matemática y con pseudocódigo cuando ayuda.

Regla de oro del sistema: **todo el tiempo de mercado usa el `epoch` del tick
(tiempo de evento, UTC)**. El reloj local (`time.Now()`) solo se usa para métricas
de recepción (latencia del feed), nunca para lógica de entrada/salida.

---

## 1. Arquitectura: flujo de datos

```
Deriv WebSocket (ticks)
   │  processTick: price = (bid+ask)/2, epoch, receivedAt
   ▼
MemoryStorage (buffer circular, máx 50.000 ticks/mercado)  +  SQLite (persistencia)
   │
   ▼
TicksToCandles  →  velas OHLCV por período
   │
   ▼
CalculateAllIndicators  →  RSI, EMA, BB, volatilidad, momentum, ADX
   │
   ▼
Strategy (CombinedStrategy / DriftStrategy)  →  Prediction {direction, confidence}
   │
   ├──► Backtest (replay histórico, sin look-ahead, spread real)
   ├──► Tracker (resolución en vivo por ticks, bid/ask)
   ├──► AnalyzeDrift (deriva sobre histórico completo)
   └──► OptimizeDuration (mejor duración por mercado)
```

---

## 2. Modelo de datos y tiempo

### Tick (`pkg/types`)
| Campo | Significado |
|---|---|
| `price` | precio medio = `(bid + ask) / 2` |
| `bid` / `ask` | precios reales (se usan para ejecución con spread) |
| `epoch` | tiempo de evento en segundos Unix (UTC) — **fuente de verdad temporal** |
| `receivedAt` | hora local de recepción (solo métricas de feed) |
| `timestamp` | `time.Unix(epoch,0).UTC()` |

### Candle
`{open, high, low, close, volume, timestamp}` — `volume` = nº de ticks en el bucket;
`timestamp` = inicio del bucket (alignado al período).

---

## 3. Agregación de velas (`internal/candles/aggregator.go`)

### 3.1 `TicksToCandles(ticks, period)`
- Bucket: `candleTime = tick.Timestamp.Truncate(period)` (alineado al período).
- Bucket nuevo: `O = H = L = C = primer precio`, `V = 1`.
- Mismo bucket: `H = max(H, p)`, `L = min(L, p)`, `C = p` (último), `V++`.
- **Los buckets sin ticks no generan vela** (no rellena huecos).

### 3.2 `GetTimeframeConfig(duration, marketType)`
Devuelve `{candlePeriod, minCandles, rsiPeriod, emaFast, emaSlow, emaTrend, lookback}`.

| Tipo | Duración | Vela | minCandles | Lookback |
|---|---|---|---|---|
| Sintético | ≤ 60 s | 5 s | 15 | 40 |
| Sintético | ≤ 180 s | 10 s | 20 | 50 |
| Sintético | > 180 s | 30 s | 25 | 60 |
| Forex | ≤ 900 s | 1 min | 15 | 50 |
| Forex | ≤ 1800 s | 2 min | 18 | 60 |
| Forex | > 1800 s | 5 min | 20 | 80 |

`rsiPeriod = 14`, `emaFast/Slow/Trend = 9/21/50` en todos los casos.

### 3.3 `ValidateCandles(candles, minRequired)`
Falla si: `len < 0.8 × minRequired` → `"insufficient_candles"`; o
`velas_con_volumen_cero / total > 0.5` → `"stale_data"`.

### 3.4 `GetMinimumTicksRequired(tfConfig, marketType)`
- Forex: `minCandles + 5`
- Sintético: `minCandles + 10`

### 3.5 `CandlesToTicks(candles)`
Convierte velas a "ticks" con `Price = close` y `Timestamp = inicio de vela`.
Así los indicadores ven una serie de cierres.

---

## 4. Indicadores (`internal/indicators/indicators.go`)

Todos operan sobre una serie de precios `p[0..n-1]` (cierres de vela). `Δᵢ = p[i] − p[i−1]`.

### 4.1 RSI — Relative Strength Index (suavizado de Wilder)
`CalculateRSI(ticks, period)`, `period = 14`. Requiere `n ≥ period+1`; si no → **50** (neutro).

1. Semilla (primeros `period` cambios):
   `avgGain = Σ_{i=1..period} max(Δᵢ,0) / period`
   `avgLoss = Σ_{i=1..period} max(−Δᵢ,0) / period`
2. Suavizado de Wilder para `i = period+1 .. n−1`:
   `avgGain = (avgGain·(period−1) + max(Δᵢ,0)) / period`
   `avgLoss = (avgLoss·(period−1) + max(−Δᵢ,0)) / period`
3. `RS = avgGain / avgLoss`  →  `RSI = 100 − 100/(1+RS)`

Casos límite: `avgLoss=0 ∧ avgGain=0 → 50`; `avgLoss=0 ∧ avgGain>0 → 100`.
**Interpretación:** 0–100. Típicamente >70 sobrecompra, <30 sobreventa; en tendencias
fuertes el RSI puede permanecer extendido (no es señal aislada).

### 4.2 EMA — Media Móvil Exponencial
`CalculateEMA(ticks, period)`, periods = 9, 21, 50.
- Si `n < period`: devuelve la SMA de todos los puntos disponibles.
- Semilla: `EMA = SMA(p[0..period−1]) = Σp/period`.
- Multiplicador: `k = 2/(period+1)`.
- Recursión para `i = period .. n−1`: `EMA ← (p[i] − EMA)·k + EMA`.

**Interpretación:** tendencia suavizada. Alineación alcista: `EMA9 > EMA21 > EMA50`.

### 4.3 SMA — Media Móvil Simple
`CalculateSMA(ticks, period)`: media de los últimos `period` cierres (si `n<period`, usa todos).

### 4.4 Bandas de Bollinger
`CalculateBollingerBands(ticks, period, k)`, `period = bb_period = 20`, `k = bb_std_dev = 2.0`.
- `middle = SMA(p, period)` (últimos `period` cierres).
- **Desviación típica poblacional**: `σ = sqrt( Σ(xᵢ − middle)² / period )`.
- `upper = middle + k·σ`, `lower = middle − k·σ`.
- Degradado: si hay `< 5` datos → bandas sintéticas `middle=p_actual`, `upper=p·1.03`, `lower=p·0.97`.

**Interpretación:** con `k=2` y distribución normal, el precio contiene ~95 % dentro.
`σ` poblacional (÷N) es la convención estándar de Bollinger.

### 4.5 BBPosition (posición dentro de Bandas, "%B" normalizado)
`CalculateBBPosition(price, bb)`:
`pos = (price − middle) / (upper − middle)`, acotado a `[-1, +1]`.
Como `upper − middle = k·σ`, el valor está en múltiplos de `k·σ`.
**Interpretación:** `+1` = banda superior, `0` = media, `−1` = banda inferior; fuera de
rango se recorta (precio más extendido que las bandas).

### 4.6 Volatilidad relativa (coeficiente de variación)
`CalculateVolatility(ticks, period)`, `period = 20` (fijo en `CalculateAllIndicators`).
Sobre los últimos `period` cierres:
- `mean = Σx / n`
- `variance = Σ(x − mean)² / n` (poblacional)
- `volatility = sqrt(variance) / |mean|`

**Es adimensional** (σ/μ) → comparable entre mercados con escalas distintas (EURUSD vs USDJPY).
**Umbrales del sistema:** operable si `< 0.05` (forex, 5 %) o `< 0.08` (sintéticos, 8 %);
por encima = "extrema, demasiado peligroso".

### 4.7 Momentum (cambio fraccional)
`CalculateMomentum(ticks, period)`, `period = 10` (fijo).
- `ap = min(period, n−1)`; `current = p[n−1]`; `past = p[n−1−ap]`.
- `momentum = (current − past) / past`  →  fracción (0.01 = +1 %).

**Interpretación:** pendiente del precio en `period` barras. positivo = impulso alcista.

### 4.8 TrendStrength — ADX "solo cierres" (Wilder), normalizado 0–1
`CalculateTrendStrength(ticks, _, _, _)`, `period = 14` (constante). Requiere `n ≥ period+2`; si no → 0.
Simplificación: al no haber high/low por tick, usa `TR = |Δ|` (cierre a cierre).
1. Semilla (`i = 1..period`): `TR = Σ|Δᵢ|`, `+DM = Σmax(Δᵢ,0)`, `−DM = Σmax(−Δᵢ,0)`.
2. `+DI = 100·(+DM)/TR`, `−DI = 100·(−DM)/TR`, `DX = 100·|+DI − −DI| / (+DI + −DI)`.
3. Suavizado de Wilder (`i = period+1 .. n−1`):
   `TR ← TR − TR/period + |Δᵢ|` (ídem `+DM`, `−DM` con sus cambios).
4. `ADX`: primer valor = media de los primeros `period` DX; luego
   `ADX ← (ADX·(period−1) + DXᵢ)/period`.
5. Devuelve `clamp(ADX,0,100)/100` → rango 0–1.

**Interpretación:** fuerza de tendencia. `> 0.25` (ADX>25) = tendencia fuerte; `< 0.20` = débil.
**Matiz:** es un ADX aproximado (solo cierres), no el ADX completo de Wilder con high/low/true-range.

### 4.9 `CalculateAllIndicators(ticks, config)` — ensamble
| Indicador | Función | Parámetro |
|---|---|---|
| RSI | `CalculateRSI` | `config.RSIPeriod` (14) |
| EMA9 / EMA21 / EMA50 | `CalculateEMA` | 9 / 21 / 50 |
| BB upper/middle/lower | `CalculateBollingerBands` | 20, k=2.0 |
| BBPosition | `CalculateBBPosition` | precio actual vs BB |
| Volatility | `CalculateVolatility` | **20 (fijo)** |
| Momentum | `CalculateMomentum` | **10 (fijo)** |
| TrendStrength | `CalculateTrendStrength` | ADX 14 |

`CalculateAllIndicatorsWithTimeframe` es igual pero toma `rsiPeriod/ema*` del `tfConfig`.

---

## 5. Divergencias RSI (`internal/indicators/divergence.go`)

`DetectRSIDivergence(ticks, config)` — requiere `n ≥ RSIPeriod + 20`.

1. Calcula el RSI en cada punto (rolling): `rsiValues[i] = RSI(ticks[:i+1])`.
2. Encuentra **pivots** (máximos/mínimos locales) de precio y de RSI en las últimas
   15–40 barras. Un pivot es tal si es extremo frente a **5 barras a cada lado**.
3. Compara los últimos 2 pivots de precio vs los últimos 2 de RSI:

| Divergencia | Precio | RSI | Tipo |
|---|---|---|---|
| Bullish | lower low | higher low | reversión alcista |
| Bearish | higher high | lower high | reversión bajista |
| Hidden Bullish | higher low | lower low | continuación alcista |
| Hidden Bearish | lower high | higher high | continuación bajista |

**Fuerza y confianza (reversión):**
- `rsiDiff = |RSI_reciente − RSI_previo|`, `priceDiffPct = |Δprecio|/precio_previo`.
- `strength = min(1, (rsiDiff/15) · (priceDiffPct·100))`.
- `confidence = 0.72 + strength·0.06` (→ máx 0.78); `+0.04` si RSI < 35 (bullish, sobreventa)
  o RSI > 65 (bearish, sobrecompra); tope final **0.82**.

**Continuación (hidden):** `strength = 0.7`, `confidence = 0.68` (fijos).

En el consenso la divergencia entra con **peso 0.55** (la más alto) y nombre `RSI_Divergence`.

---

## 6. Patrones avanzados (`internal/indicators/patterns.go`)

`DetectAdvancedPatterns(ticks)` — requiere `n ≥ 50`. Prueba detectores **en orden** y
devuelve el primero que matchee. Pivots con ventana de 3 barras, lookback 30–40.

| Patrón | Detección (resumen) | Dirección | Confianza |
|---|---|---|---|
| Head & Shoulders | 3 picos; cabeza > ambos hombros; hombros a ≤1.5 %; precio a ≤1.5 % de la neckline | DOWN | `0.74 + strength·0.06` (0.74–0.80) |
| Inverse H&S | espejo (3 valles; cabeza < hombros) | UP | 0.74–0.80 |
| Double Top | 2 picos a ≤0.8 %; precio < pico·0.997 (ruptura) | DOWN | `0.70 + min(0.08, strength·30)` |
| Double Bottom | espejo; precio > valle·1.003 | UP | ídem |
| Triple Top | 3 picos a ≤1 % de la media; precio < p3·0.995 | DOWN | **0.76** (fijo), strength 0.85 |
| Triple Bottom | espejo | UP | 0.76 |
| Ascending Triangle | techo plano (<1 %) + mínimos subiendo (>0.5 %) | UP | 0.68 |
| Descending Triangle | suelo plano + máximos bajando | DOWN | 0.68 |
| Wedges / Flags | **stub: no implementados** (devuelven NoPattern) | — | — |

`strength` de H&S = `min(1, headHeight·50)` con `headHeight = (head − neckline)/neckline`.
En el consenso entra con **peso 0.45**, nombre `Advanced_Pattern`.

> ⚠️ Wedges y Flags están declarados pero **no implementados** (siempre NoPattern).

---

## 7. Estrategias y consenso (`internal/strategy/`)

Cada estrategia emite señales `StrategySignal {Name, Direction, Confidence, Weight}`.

### 7.1 Señales y pesos por estrategia
- **VolatilityStrategy**: `MeanReversion` (0.45), `Momentum` (0.35), `BollingerBands` (0.25),
  `RSI` (0.15), `EMACrossover` (0.30).
- **CrashBoomStrategy**: `SpikeDetection` (0.50), `BetweenSpikeTrend` (0.30),
  `PreSpikeVolatility` (0.25), `PostSpikeRecovery` (0.20). *(hoy sobrescrita por la deriva)*.
- **ForexStrategy**: `StrongTrend` (0.45), `ConfirmedCrossover` (0.40),
  `SupportResistance` (0.35), `MomentumContinuation` (0.30).
- **Globales** (cualquier mercado): `RSI_Divergence` (0.55), `Advanced_Pattern` (0.45).

### 7.2 Consenso (`marketAwareConsensus` en combined.go)
1. Suma votos: `upVotes`, `downVotes`; `upConfidence = Σ(confidence·weight)`, `upWeight = Σweight` (ídem down).
2. `voteRatio = lado_ganador / totalVotes`; se exige `voteRatio ≥ requiredAgreement = 0.40`.
3. Dirección = lado con más votos (si supera el umbral); si empatan/empate → `NONE`.
4. `confidence = confidence_lado / weight_lado` (**media ponderada**).
5. Puerta de calidad: si `confidence < config.MinConfidence` (default **0.50**) → `NONE`.

### 7.3 Boost de calidad (en `Engine.Predict`)
Si hay ≥ `2·minCandles` velas: `confidence *= 1.05`, tope **0.95**.

---

## 8. Estrategia de deriva (crash/boom) (`internal/strategy/drift.go`)

Para mercados `crash_boom` **reemplaza** el análisis de indicadores (Opción A aprobada):
- **Crash → UP**, **Boom → DOWN** (deriva estructural del producto).
- `confidence = 0.90` (fija). Razón: `[drift] ...`.
- Justificación validada: crash UP 82–94 %, boom DOWN 83–94 % (5 días); a 30 s 88–98 %.
- No usa indicadores ni consenso: la señal es siempre la dirección de deriva.

---

## 9. Motor de backtest (`internal/predictor/backtest.go`)

Replay histórico **sin look-ahead**. Constantes: ventana `300` velas, evalúa hasta
`1200` velas recientes, calentamiento `60` velas, muestra mínima estadística `30`.

### 9.1 Reglas de ejecución
1. **Señal** en el cierre de cada vela, usando solo cierres ≤ esa vela (ventana móvil de 300).
2. **Entrada** = primer tick con `epoch ≥ cierre de vela`.
3. **Un solo trade abierto** por mercado (las señales solapadas se omiten → `skipped_overlap`).
4. **Salida** = primer tick con `epoch ≥ entrada + duración`.
5. **Ejecución con spread real** (bid/ask del tick):
   - UP: entra al **ask**, sale al **bid**.
   - DOWN: entra al **bid**, sale al **ask**.
   - Sin bid/ask → fallback a precio medio (se marca `spread_cost_applied=false`).
6. **P/L**: ganancia = `+stake·payout`; pérdida = `−stake`. Gana si UP y `exit>entry`, o DOWN y `exit<entry`.

### 9.2 Métricas
- `WinRate = wins/trades · 100`.
- **Break-even** = `1/(1+payout) · 100`. (payout 0.85 → 54.05 %; 0.884 → 53.08 %.)
- **IC Wilson 95 %** de `wins/trials` (z=1.959963985):
  - `den = 1 + z²/n`, `center = p + z²/(2n)`, `spread = z·√(p(1−p)/n + z²/(4n²))`
  - `low = (center−spread)/den`, `high = (center+spread)/den`, acotado [0,1], ×100.
- `ReturnOnStakePct = P/L_total/(trades·stake) · 100`.
- `MaxDrawdown` = mayor caída pico-valle del P/L acumulado.
- `ProfitFactor = beneficio_bruto / pérdida_bruta`.
- **Línea base** (mismas velas, sin regla de solapamiento): siempre-UP gana si
  `exit_bid > entry_ask`; siempre-DOWN si `exit_ask < entry_bid`. Compara la estrategia
  contra "apostar siempre a un lado".
- **Walk-forward**: parte el rango evaluado en `N` tramos contiguos y reporta trades/win/P/L por tramo.
- **Buckets de confianza**: <65 %, 65–70 %, 70–75 %, ≥75 %.
- Si `trades < 30` → nota de "muestra pequeña, no concluyente".

---

## 10. Análisis de deriva (`internal/predictor/drift.go`)

`AnalyzeDrift(db, market, duration)` — usa velas **persistidas** (backbone continuo:
30 s en sintéticos, 1 min en forex). Mide la **deriva bruta** (cierres, sin spread):
- `lookahead = duration / periodSeconds` (mín. 1).
- Para cada vela `i` (con `i+lookahead < n`): `entry = close[i]`, `exit = close[i+lookahead]`.
  - UP gana si `exit > entry`; DOWN si `exit < entry`; empata si igual.
- `upRate/downRate = wins/evaluated · 100`; `driftDirection` = el mayor; `driftStrength = |up−down|`.
- Desglose **por día** (`by_day`) para ver estabilidad.

**Uso:** confirmar que una deriva estructural existe y es estable en el histórico completo
(no solo la ventana del backtest). Es la herramienta que validó crash→UP / boom→DOWN.

---

## 11. Optimizador de duración (`internal/predictor/optimize.go`)

`OptimizeDuration(market, durations[])`: ejecuta el **backtest** (con spread) para cada
duración candidata y reporta por cada una: win rate, IC Wilson, trades, P/L, break-even,
`above_break_even` y `sufficient_sample (≥30)`. `best` = mayor win rate entre las de muestra
suficiente. Respuesta: "qué duración maximiza la ventaja".

---

## 12. Tracker en vivo (`internal/tracker/tracker.go`)

Resolución **dirigida por ticks** (no por reloj), idéntica a lasemántica del backtest:
- `TrackPrediction(pred, signalEpoch)`: dedupe por `(market, duración, signalEpoch)`;
  entrada = primer tick `≥ signalEpoch`; `expiry = entryEpoch + duración`.
- `OnTick(tick)`: cuando llega un tick con `epoch ≥ expiry` → resuelve.
- Salida = primer tick `≥ expiry`; UP sale al **bid**, DOWN al **ask**; gana según movimiento;
  P/L = `stake·payout` o `−stake`. Persiste pendientes/resultados en SQLite.

---

## 13. Payout (`internal/payout/payout.go`)

- **Payout real**: API de propuestas de Deriv vía WebSocket (`underlying_symbol`).
  Tasa neta = `payout/stake − 1`. Caché TTL (default 600 s). `payout_source = "deriv_proposal"`.
- **Fallback**: `payout_rate` de config (0.85) si la proposal no responde. `payout_source = "config_fallback"`.
- El break-even se calcula con el payout usado (real o asumido), y la respuesta lo etiqueta.

---

## 14. API y cómo interpretar la salida

| Endpoint | Devuelve | Cómo interpretarlo |
|---|---|---|
| `/api/health` | estado, `active_markets`, `stale_markets`, `feed_lag_seconds`, `feed_skew_seconds`, `persistence` | salud del feed/servicio |
| `/api/markets` | por mercado: `tick_count`, `latest_price`, `last_tick_unix`, `tick_age_seconds`, `stale` | `stale=true` → sin datos frescos |
| `/api/predict/:market/:duration` | `direction`, `confidence`, `reason`, `indicators`, `signal_epoch` | `NONE` = sin señal (no operar) |
| `/api/predict/all/:duration` | mapa mercado→predicción | visión global |
| `/api/indicators/:market/:duration?limit=N` | velas OHLCV + indicadores por vela | serie para análisis gráfico |
| `/api/backtest/:market/:duration?limit=N&walkforward=M` | `BacktestResult` | rendimiento neto (spread) |
| `/api/optimize/:market?durations=30,60,...` | `DurationOptimization` | mejor duración |
| `/api/drift/:market/:duration` | `DriftResult` (up/down, `by_day`) | deriva bruta + estabilidad |
| `/api/stats` `/api/stats/:market` | `Stats`: win_rate, P/L, streaks, recent_trades | rendimiento en vivo |
| `/api/results/:market` | trades resueltos | detalle |
| `/api/performance` | resumen texto | global |
| `/api/metrics` | métricas operativas | monitoreo |
| `/live` `/ready` | sondas | liveness/readiness |
| WS `/api/stream/:market?duration=N` | predicciones en vivo | tiempo real |

**Reglas de interpretación:**
- `direction`: `UP`/`DOWN`/`NONE`. Solo se opera con señal no-NONE.
- `confidence`: 0–1. En deriva es 0.90 (bien calibrada); en indicadores es media ponderada.
- **Ventaja real** ⇔ `win_rate > break_even_win_rate` **y** el IC inferior > break-even **y** muestra ≥ 30.
- `stale`/`feed_lag`: si el feed está viejo, los datos no son confiables.

---

## 15. Constantes y umbrales clave

| Concepto | Valor |
|---|---|
| Buffer ticks/mercado | 50.000 |
| Indicadores | RSI 14 · EMA 9/21/50 · BB 20 (k=2) · volatilidad 20 · momentum 10 · ADX 14 |
| Consenso | `requiredAgreement = 0.40` · `minConfidence` default 0.50 |
| Boost de calidad | ×1.05, tope 0.95 |
| Divergencia | base 0.72, tope 0.82; hidden 0.68 |
| Patrones | 0.68–0.80 (triple 0.76 fijo) |
| Deriva (crash/boom) | confianza 0.90 |
| Backtest | ventana 300 · evalúa 1200 · calentamiento 60 · muestra mín. 30 |
| Payout fallback | 0.85 → break-even 54.05 % |
| Volatilidad "extrema" | sintéticos 0.08 · forex 0.05 |
| Tick obsoleto | > 150 s |
| Wilson z | 1.959963985 |
| Persistencia | ticks 48 h · velas 120 días · resultados 365 días |

---

## 16. Guía de análisis (base para el skill)

### Qué es fiable
- **Crash/Boom — deriva**: ventaja estructural validada (crash→UP 82–94 %, boom→DOWN 83–94 %;
  a 30 s 88–98 %), estable 7/7 días (mín. 90 %). **Operable a 30 s.** Es el único borde validado.

### Qué NO es fiable
- **Volatilidad**: sin deriva (50/50); el mejor caso (vol_50) fue ruido (IC cruzaba break-even).
- **Confianza de indicadores**: descalibrada (0.65–0.75 → ~40 % real).
- **Forex**: feed dependiente de Deriv (intermitente); sin estrategia validada.

### Método para evaluar cualquier idea
1. ¿`win_rate > break_even`? ¿El **IC inferior** también? ¿Muestra ≥ 30 (mejor >100)?
2. ¿Supera la **línea base** (siempre-UP/DOWN)? Si no, la estrategia no aporta.
3. ¿Es **robusta** por día/tramo (walk-forward, `by_day`)? ¿O depende de una ventana?
4. ¿Está **ajustada a spread** (backtest) o es bruta (deriva)? El neto manda.

### Herramientas
- Deriva + estabilidad: `/api/drift`. Duración óptima: `/api/optimize`. Neto + walk-forward: `/api/backtest`.
- Datos crudos: SQLite (`data/otc-predictor.db`): ticks 48 h, velas 120 días, resultados 365 días.

### Matices siempre presentes
- Payout puede ser **asumido** (0.85) → verificar el real en Deriv.
- Deriva = **bruta**; backtest = **neto** (spread). El neto es la referencia de rentabilidad.
- Los spikes son pérdidas **inherenciales** (2–12 % en crash/boom), no filtrables.
- **Histórico ≠ futuro**: la deriva es mecánica del producto (robusta), pero todo rendimiento
  pasado es punto de partida, no garantía.

---

*Fin del análisis. Fuente: código en `internal/` verificado el 2026-12-24. Este documento
es la base informativa para construir el skill de análisis de datos.*
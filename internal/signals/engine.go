// Package signals implements the Boom & Crash entry-signal agent.
//
// It continuously evaluates every boom/crash market and emits two SEPARATE
// signal families, honestly labelled:
//
//   - DRIFT (validated): the structural drift verdict (full-history viability
//     via predictor.Decide — positive expectancy, stable across days) is
//     confirmed by the live tape (recent candles drifting in the same
//     direction). This is the only edge validated by data for crash/boom.
//   - SPIKE (experimental): the spike-timing window is open (the crash/boom
//     strategy's spike detection reports an imminent spike). NOT validated —
//     spikes are inherent losses (2-12%); this signal is informational only.
//
// The agent NEVER executes anything: it only reports. The decision and the
// entry are always the user's.
package signals

import (
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"otc-predictor/internal/candles"
	"otc-predictor/internal/indicators"
	"otc-predictor/internal/persistence"
	"otc-predictor/internal/predictor"
	"otc-predictor/internal/storage"
	"otc-predictor/internal/strategy"
	"otc-predictor/pkg/types"

	"github.com/google/uuid"
)

// Signal type identifiers.
const (
	TypeDrift = "DRIFT" // validated structural drift, live-confirmed
	TypeSpike = "SPIKE" // experimental spike timing — NOT validated
)

// staleFeedSeconds is how long a market may go without a tick before the agent
// skips it (same idea as the API's stale threshold, a bit more lenient).
const staleFeedSeconds = 180

// Signal is one emitted entry-signal alert.
type Signal struct {
	ID          string    `json:"id"`
	Timestamp   time.Time `json:"timestamp"` // UTC
	Type        string    `json:"type"`      // "DRIFT" | "SPIKE"
	Validated   bool      `json:"validated"` // DRIFT=true (validated edge); SPIKE=false
	Market      string    `json:"market"`
	Direction   string    `json:"direction"`   // "UP" | "DOWN"
	Duration    int       `json:"duration"`    // seconds
	Probability float64   `json:"probability"` // % drift rate (0 for SPIKE)
	Expectancy  float64   `json:"expectancy"`  // EV per unit staked (0 for SPIKE)
	Confidence  float64   `json:"confidence"`
	Price       float64   `json:"price"`
	Reason      string    `json:"reason"`
	Note        string    `json:"note,omitempty"` // honesty caveat / extra context
	StableDays  int       `json:"stable_days,omitempty"`
	TotalDays   int       `json:"total_days,omitempty"`
}

// MarketState is the agent's current view of one market (dashboard panel).
type MarketState struct {
	Market          string     `json:"market"`
	Stale           bool       `json:"stale"`
	TickAgeSeconds  int64      `json:"tick_age_seconds"`
	Price           float64    `json:"price"`
	Viable          bool       `json:"viable"`
	DriftDirection  string     `json:"drift_direction"`
	Probability     float64    `json:"probability"`
	Expectancy      float64    `json:"expectancy"`
	StableDays      int        `json:"stable_days"`
	TotalDays       int        `json:"total_days"`
	Aligned         bool       `json:"aligned"`      // live tape confirms the drift right now
	LiveRate        float64    `json:"live_rate"`    // fraction of recent candles in drift direction
	SpikeWindow     bool       `json:"spike_window"` // spike-timing window open (experimental)
	SpikeDirection  string     `json:"spike_direction,omitempty"`
	SpikeConfidence float64    `json:"spike_confidence,omitempty"`
	LastDriftSignal *time.Time `json:"last_drift_signal,omitempty"`
	LastSpikeSignal *time.Time `json:"last_spike_signal,omitempty"`
}

type cachedDecision struct {
	d     predictor.Decision
	until time.Time
}

// Engine evaluates boom/crash markets on a fixed cycle and records signals.
type Engine struct {
	store    *storage.MemoryStorage
	cfg      types.SignalsConfig
	stratCfg types.StrategyConfig

	markets   []string
	decideFn  func(market string, duration int) predictor.Decision
	crashBoom *strategy.CrashBoomStrategy

	// nowFn is injectable for tests.
	nowFn func() time.Time

	mu           sync.Mutex
	history      []Signal
	states       map[string]*MarketState
	lastDrift    map[string]time.Time
	lastDriftDir map[string]string
	lastSpike    map[string]time.Time
	spikeWindow  map[string]bool
	decideCache  map[string]cachedDecision
}

// NewEngine creates the signal agent. db may be nil (viability then reports
// "persistencia desactivada" and no DRIFT signal is ever emitted — honest
// behavior without history). allMarkets is the full configured market list;
// requested narrows it (empty = every crash/boom market).
func NewEngine(store *storage.MemoryStorage, db *persistence.DB, cfg types.SignalsConfig, stratCfg types.StrategyConfig, allMarkets []string) *Engine {
	// Defaults for anything left zero.
	if cfg.Duration <= 0 {
		cfg.Duration = 30
	}
	if cfg.PollSeconds <= 0 {
		cfg.PollSeconds = 10
	}
	if cfg.DecisionCacheSeconds <= 0 {
		cfg.DecisionCacheSeconds = 120
	}
	if cfg.DriftCooldownSeconds <= 0 {
		cfg.DriftCooldownSeconds = 600
	}
	if cfg.SpikeCooldownSeconds <= 0 {
		cfg.SpikeCooldownSeconds = 120
	}
	if cfg.AlignmentLookback <= 0 {
		cfg.AlignmentLookback = 12
	}
	if cfg.AlignmentMinRate <= 0 || cfg.AlignmentMinRate > 1 {
		cfg.AlignmentMinRate = 0.65
	}
	if cfg.MaxHistory <= 0 {
		cfg.MaxHistory = 300
	}

	markets := pickMarkets(cfg.Markets, allMarkets)

	e := &Engine{
		store:        store,
		cfg:          cfg,
		stratCfg:     stratCfg,
		markets:      markets,
		nowFn:        time.Now,
		states:       make(map[string]*MarketState),
		lastDrift:    make(map[string]time.Time),
		lastDriftDir: make(map[string]string),
		lastSpike:    make(map[string]time.Time),
		spikeWindow:  make(map[string]bool),
		decideCache:  make(map[string]cachedDecision),
		crashBoom:    strategy.NewCrashBoomStrategy(stratCfg),
	}

	if db == nil {
		e.decideFn = func(market string, duration int) predictor.Decision {
			return predictor.Decide(nil, market, duration)
		}
	} else {
		e.decideFn = func(market string, duration int) predictor.Decision {
			return predictor.Decide(db, market, duration)
		}
	}

	return e
}

// pickMarkets resolves the watched markets: explicit list (intersected with the
// configured ones) or every crash/boom market.
func pickMarkets(requested, all []string) []string {
	out := []string{}
	if len(requested) > 0 {
		want := make(map[string]bool, len(requested))
		for _, m := range requested {
			want[strings.ToLower(strings.TrimSpace(m))] = true
		}
		for _, m := range all {
			if want[strings.ToLower(m)] {
				out = append(out, m)
			}
		}
		sort.Strings(out)
		return out
	}
	for _, m := range all {
		if strategy.IsCrashBoomMarket(m) {
			out = append(out, m)
		}
	}
	sort.Strings(out)
	return out
}

// Markets returns the watched market list.
func (e *Engine) Markets() []string { return e.markets }

// Duration returns the configured trade duration.
func (e *Engine) Duration() int { return e.cfg.Duration }

// Run evaluates every cycle until stop is closed.
func (e *Engine) Run(stop <-chan struct{}) {
	log.Printf("🚨 Signal agent started: %d boom/crash markets, cycle %ds, duration %ds (DRIFT validated + SPIKE experimental=%v)",
		len(e.markets), e.cfg.PollSeconds, e.cfg.Duration, e.cfg.SpikeEnabled)

	e.cycle() // first pass immediately

	ticker := time.NewTicker(time.Duration(e.cfg.PollSeconds) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			e.cycle()
		case <-stop:
			log.Println("🚨 Signal agent stopped")
			return
		}
	}
}

func (e *Engine) cycle() {
	now := e.nowFn().UTC()
	for _, market := range e.markets {
		e.processMarket(market, now)
	}
}

// processMarket evaluates one market and emits signals when warranted.
func (e *Engine) processMarket(market string, now time.Time) {
	// Skip markets with no fresh feed — signals on stale data are noise.
	lastEpoch := e.store.GetLatestEpoch(market)
	age := e.store.FeedNow() - lastEpoch
	if lastEpoch == 0 || age > staleFeedSeconds {
		e.mu.Lock()
		st := e.states[market]
		if st == nil {
			st = &MarketState{Market: market}
			e.states[market] = st
		}
		st.Stale = true
		st.TickAgeSeconds = age
		e.mu.Unlock()
		return
	}

	ticks := e.store.GetTicks(market, 2000)
	if len(ticks) < 60 {
		return // not enough data yet
	}
	price := ticks[len(ticks)-1].Price

	// 1) Structural viability (cached: drift changes slowly).
	dec := e.decision(market)

	// 2) Live alignment: recent confirmed candles must drift in the same
	//    direction as the validated verdict. This is the "strong alignment"
	//    gate that keeps the agent from alerting on every cycle.
	liveRate, lookback := e.alignmentRate(ticks, dec.Action)
	aligned := dec.Viable && dec.Action != "NONE" && lookback > 0 && liveRate >= e.cfg.AlignmentMinRate

	// 3) Spike-timing window (experimental, reuses the program's own spike
	//    detection so the agent stays consistent with the strategy layer).
	spikeDir, spikeConf, spikeReason := "NONE", 0.0, ""
	if e.cfg.SpikeEnabled {
		inds := indicators.CalculateAllIndicators(ticks, e.stratCfg)
		for _, s := range e.crashBoom.Analyze(ticks, inds, market) {
			if (s.Name == "SpikeDetection" || s.Name == "PreSpikeVolatility") && s.Direction != "NONE" {
				spikeDir, spikeConf, spikeReason = s.Direction, s.Confidence, s.Reason
				break
			}
		}
	}

	e.mu.Lock()
	// NOTE: no defer — the lock is released explicitly below so the emission
	// log (which reads History) can run outside the critical section.

	// --- DRIFT emission (validated) ---
	emittedDrift := false
	if aligned {
		dirChanged := e.lastDriftDir[market] != "" && e.lastDriftDir[market] != dec.Action
		lastAt, hasLast := e.lastDrift[market]
		cooldownOK := !hasLast || now.Sub(lastAt) >= time.Duration(e.cfg.DriftCooldownSeconds)*time.Second
		if dirChanged || cooldownOK {
			sig := Signal{
				ID:          uuid.New().String(),
				Timestamp:   now,
				Type:        TypeDrift,
				Validated:   true,
				Market:      market,
				Direction:   dec.Action,
				Duration:    e.cfg.Duration,
				Probability: dec.Probability,
				Expectancy:  dec.Expectancy,
				Confidence:  0.90,
				Price:       price,
				Reason: fmt.Sprintf("Alineación fuerte: deriva estructural %s %.1f%% (estable %d/%d días) confirmada en vivo — %.0f%% de las últimas %d velas en la dirección",
					dec.Action, dec.Probability, dec.StableDays, dec.TotalDays, liveRate*100, lookback),
				Note:       "Deriva validada (crash/boom). Apoyo, no ejecución: la decisión y la entrada son tuyas.",
				StableDays: dec.StableDays,
				TotalDays:  dec.TotalDays,
			}
			e.pushLocked(sig)
			e.lastDrift[market] = now
			e.lastDriftDir[market] = dec.Action
			emittedDrift = true
		}
	}

	// --- SPIKE emission (experimental) ---
	emittedSpike := false
	if e.cfg.SpikeEnabled && spikeDir != "NONE" {
		windowNow := true
		prev := e.spikeWindow[market]
		lastSp, hasSp := e.lastSpike[market]
		spikeCooldownOK := !hasSp || now.Sub(lastSp) >= time.Duration(e.cfg.SpikeCooldownSeconds)*time.Second
		if !prev || spikeCooldownOK {
			sig := Signal{
				ID:         uuid.New().String(),
				Timestamp:  now,
				Type:       TypeSpike,
				Validated:  false,
				Market:     market,
				Direction:  spikeDir,
				Duration:   e.cfg.Duration,
				Confidence: spikeConf,
				Price:      price,
				Reason:     fmt.Sprintf("SPIKE TIMING EXPERIMENTAL (%s): ventana de spike cerca — sin ventaja validada; los spikes son pérdidas inherenciales (2-12%%)", spikeReason),
				Note:       "⚠️ EXPERIMENTAL: el spike-timing NO está validado por datos. Puramente informativo.",
			}
			e.pushLocked(sig)
			e.lastSpike[market] = now
			emittedSpike = true
		}
		e.spikeWindow[market] = windowNow
	} else {
		e.spikeWindow[market] = false
	}

	// --- State snapshot for the dashboard ---
	st := e.states[market]
	if st == nil {
		st = &MarketState{Market: market}
		e.states[market] = st
	}
	st.Stale = false
	st.TickAgeSeconds = age
	st.Price = price
	st.Viable = dec.Viable
	st.DriftDirection = dec.Direction
	st.Probability = dec.Probability
	st.Expectancy = dec.Expectancy
	st.StableDays = dec.StableDays
	st.TotalDays = dec.TotalDays
	st.Aligned = aligned
	st.LiveRate = liveRate
	st.SpikeWindow = spikeDir != "NONE"
	st.SpikeDirection = spikeDir
	st.SpikeConfidence = spikeConf
	if t, ok := e.lastDrift[market]; ok {
		st.LastDriftSignal = &t
	}
	if t, ok := e.lastSpike[market]; ok {
		st.LastSpikeSignal = &t
	}
	e.mu.Unlock()

	if emittedDrift || emittedSpike {
		for _, s := range e.History(2, "") {
			if s.Timestamp.Equal(now) {
				log.Printf("🚨 SIGNAL [%s] %s %s (%s) prob=%.1f%% conf=%.0f%% price=%.4f",
					s.Type, s.Market, s.Direction, map[bool]string{true: "validated", false: "experimental"}[s.Validated],
					s.Probability, s.Confidence*100, s.Price)
			}
		}
	}
}

// pushLocked appends a signal to the ring buffer (caller holds the lock).
func (e *Engine) pushLocked(s Signal) {
	e.history = append(e.history, s)
	if len(e.history) > e.cfg.MaxHistory {
		e.history = e.history[len(e.history)-e.cfg.MaxHistory:]
	}
}

// alignmentRate computes the fraction of the last `lookback` confirmed candles
// that closed in the given direction. Returns (rate, lookbackUsed).
func (e *Engine) alignmentRate(ticks []types.Tick, direction string) (float64, int) {
	if direction == "" || direction == "NONE" {
		return 0, 0
	}
	tf := candles.GetTimeframeConfig(e.cfg.Duration, "crash_boom")
	candleData := candles.TicksToCandles(ticks, tf.CandlePeriod)
	if len(candleData) < 2 {
		return 0, 0
	}
	// The last bucket may still be forming; only confirmed candles count.
	confirmed := candleData[:len(candleData)-1]

	lb := e.cfg.AlignmentLookback
	if lb > len(confirmed) {
		lb = len(confirmed)
	}
	if lb <= 0 {
		return 0, 0
	}
	window := confirmed[len(confirmed)-lb:]

	aligned := 0
	for _, c := range window {
		if direction == "UP" && c.Close > c.Open {
			aligned++
		} else if direction == "DOWN" && c.Close < c.Open {
			aligned++
		}
	}
	return float64(aligned) / float64(lb), lb
}

// decision returns the cached viability verdict for a market.
func (e *Engine) decision(market string) predictor.Decision {
	e.mu.Lock()
	if c, ok := e.decideCache[market]; ok && e.nowFn().Before(c.until) {
		e.mu.Unlock()
		return c.d
	}
	e.mu.Unlock()

	// Evaluated outside the lock: a full-history drift analysis can take a moment.
	d := e.decideFn(market, e.cfg.Duration)

	e.mu.Lock()
	e.decideCache[market] = cachedDecision{d: d, until: e.nowFn().Add(time.Duration(e.cfg.DecisionCacheSeconds) * time.Second)}
	e.mu.Unlock()
	return d
}

// History returns the most recent signals (newest first), optionally filtered
// by type ("", "DRIFT" or "SPIKE).
func (e *Engine) History(limit int, typ string) []Signal {
	if limit <= 0 || limit > e.cfg.MaxHistory {
		limit = e.cfg.MaxHistory
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	out := make([]Signal, 0, limit)
	for i := len(e.history) - 1; i >= 0 && len(out) < limit; i-- {
		s := e.history[i]
		if typ != "" && !strings.EqualFold(s.Type, typ) {
			continue
		}
		out = append(out, s)
	}
	return out
}

// Status returns the per-market state snapshot (sorted by market).
func (e *Engine) Status() []MarketState {
	e.mu.Lock()
	defer e.mu.Unlock()

	out := make([]MarketState, 0, len(e.states))
	for _, st := range e.states {
		out = append(out, *st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Market < out[j].Market })
	return out
}

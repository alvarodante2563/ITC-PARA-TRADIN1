package signals

import (
	"testing"
	"time"

	"otc-predictor/internal/predictor"
	"otc-predictor/internal/storage"
	"otc-predictor/pkg/types"
)

// testStrategyConfig mirrors config.yaml strategy defaults (avoids zero-value
// indicator edge cases).
func testStrategyConfig() types.StrategyConfig {
	return types.StrategyConfig{
		MinConfidence: 0.50,
		RSIPeriod:     14,
		EMAFast:       9,
		EMASlow:       21,
		EMATrend:      50,
		BBPeriod:      20,
		BBStdDev:      2.0,
	}
}

// makeTicks builds n ticks, 1s apart, ending "now" (fresh for FeedNow checks).
func makeTicks(market string, n int, priceFn func(i int) float64) []types.Tick {
	now := time.Now()
	ticks := make([]types.Tick, n)
	for i := 0; i < n; i++ {
		ts := now.Add(-time.Duration(n-i) * time.Second)
		ticks[i] = types.Tick{
			Market:    market,
			Price:     priceFn(i),
			Timestamp: ts,
			Epoch:     ts.Unix(),
		}
	}
	return ticks
}

func viableDecision(direction string) predictor.Decision {
	return predictor.Decision{
		Market:      "x",
		MarketType:  "crash_boom",
		Duration:    30,
		Action:      direction,
		Viable:      true,
		Direction:   direction,
		Probability: 90.0,
		BreakEven:   54.05,
		Expectancy:  0.68,
		PayoutRate:  0.85,
		StableDays:  14,
		TotalDays:   14,
		GeneratedAt: time.Now().UTC(),
	}
}

func notViableDecision() predictor.Decision {
	return predictor.Decision{
		Market:      "x",
		MarketType:  "crash_boom",
		Duration:    30,
		Action:      "NONE",
		Viable:      false,
		Direction:   "NONE",
		GeneratedAt: time.Now().UTC(),
	}
}

// TestPickMarkets checks market resolution: empty request = all crash/boom;
// explicit request intersects with the configured list.
func TestPickMarkets(t *testing.T) {
	all := []string{"volatility_100_1s", "crash_300_1s", "boom_500_1s", "frxEURUSD", "boom_300_1s"}

	got := pickMarkets(nil, all)
	if len(got) != 3 {
		t.Fatalf("expected 3 crash/boom markets, got %d: %v", len(got), got)
	}

	got = pickMarkets([]string{"boom_300_1s", "nope"}, all)
	if len(got) != 1 || got[0] != "boom_300_1s" {
		t.Fatalf("expected [boom_300_1s], got %v", got)
	}
}

// TestDriftSignalEmittedWithCooldown: a viable DOWN verdict + a live tape
// drifting DOWN emits exactly one DRIFT signal, suppressed during cooldown and
// re-emitted after it.
func TestDriftSignalEmittedWithCooldown(t *testing.T) {
	store := storage.NewMemoryStorage(5000)
	// Boom market with a steady downward drift (validated direction for boom).
	store.LoadMarketTicks("boom_300_1s", makeTicks("boom_300_1s", 200, func(i int) float64 {
		return 100.0 - 0.02*float64(i)
	}))

	cfg := types.SignalsConfig{
		Enabled:              true,
		Duration:             30,
		PollSeconds:          10,
		DecisionCacheSeconds: 120,
		DriftCooldownSeconds: 600,
		AlignmentLookback:    12,
		AlignmentMinRate:     0.65,
		SpikeEnabled:         false,
		MaxHistory:           300,
	}
	e := NewEngine(store, nil, cfg, testStrategyConfig(), []string{"boom_300_1s"})
	e.decideFn = func(market string, duration int) predictor.Decision { return viableDecision("DOWN") }

	base := time.Now()
	e.nowFn = func() time.Time { return base }

	e.cycle()
	if n := len(e.History(0, TypeDrift)); n != 1 {
		t.Fatalf("expected 1 DRIFT signal after first cycle, got %d", n)
	}
	sig := e.History(1, TypeDrift)[0]
	if sig.Type != TypeDrift || !sig.Validated || sig.Direction != "DOWN" || sig.Market != "boom_300_1s" {
		t.Fatalf("unexpected signal: %+v", sig)
	}

	// Same instant: cooldown must suppress a second signal.
	e.cycle()
	if n := len(e.History(0, TypeDrift)); n != 1 {
		t.Fatalf("cooldown violated: got %d DRIFT signals", n)
	}

	// After the cooldown elapses: re-emitted.
	e.nowFn = func() time.Time { return base.Add(601 * time.Second) }
	e.cycle()
	if n := len(e.History(0, TypeDrift)); n != 2 {
		t.Fatalf("expected re-emission after cooldown, got %d DRIFT signals", n)
	}

	// Live alignment must be reflected in the status snapshot.
	st := e.Status()
	if len(st) != 1 || !st[0].Aligned || !st[0].Viable || st[0].LiveRate < 0.65 {
		t.Fatalf("unexpected status: %+v", st)
	}
}

// TestSpikeSignalExperimental: with the program's own spike detector reporting
// an open spike window, a SPIKE (validated=false) signal is emitted once per
// window/cooldown — never mixed with DRIFT.
func TestSpikeSignalExperimental(t *testing.T) {
	store := storage.NewMemoryStorage(5000)

	// 1500 ticks; spikes (+2.5%) at indices 300, 600, 900, 1200 → the last
	// spike sits at ~99.7% of the average interval → spike-due window open.
	const n = 1500
	spikes := map[int]bool{300: true, 600: true, 900: true, 1200: true}
	store.LoadMarketTicks("boom_500_1s", makeTicks("boom_500_1s", n, func(i int) float64 {
		p := 100.0 - 0.005*float64(i) // slow downward drift between spikes
		if spikes[i] {
			p *= 1.025 // boom spike upward
		}
		return p
	}))

	cfg := types.SignalsConfig{
		Enabled:              true,
		Duration:             30,
		PollSeconds:          10,
		DecisionCacheSeconds: 120,
		DriftCooldownSeconds: 600,
		AlignmentLookback:    12,
		AlignmentMinRate:     0.65,
		SpikeEnabled:         true,
		SpikeCooldownSeconds: 120,
		MaxHistory:           300,
	}
	e := NewEngine(store, nil, cfg, testStrategyConfig(), []string{"boom_500_1s"})
	// Not viable → no DRIFT signals; only the experimental SPIKE can appear.
	e.decideFn = func(market string, duration int) predictor.Decision { return notViableDecision() }

	base := time.Now()
	e.nowFn = func() time.Time { return base }

	e.cycle()
	spikes1 := e.History(0, TypeSpike)
	if len(spikes1) != 1 {
		t.Fatalf("expected 1 SPIKE signal after first cycle, got %d", len(spikes1))
	}
	if spikes1[0].Validated {
		t.Fatalf("SPIKE signal must be Validated=false (experimental)")
	}
	if spikes1[0].Direction != "UP" {
		t.Fatalf("boom spike direction must be UP, got %s", spikes1[0].Direction)
	}
	if n := len(e.History(0, TypeDrift)); n != 0 {
		t.Fatalf("no DRIFT signal expected when not viable, got %d", n)
	}

	// Same instant: suppressed (window already open + cooldown).
	e.cycle()
	if n := len(e.History(0, TypeSpike)); n != 1 {
		t.Fatalf("spike cooldown violated: got %d SPIKE signals", n)
	}

	// After cooldown with the window still open: re-emitted.
	e.nowFn = func() time.Time { return base.Add(121 * time.Second) }
	e.cycle()
	if n := len(e.History(0, TypeSpike)); n != 2 {
		t.Fatalf("expected re-emission after spike cooldown, got %d", n)
	}

	st := e.Status()
	if len(st) != 1 || !st[0].SpikeWindow {
		t.Fatalf("status should report an open spike window: %+v", st)
	}
}

// TestNotAlignedNoDriftSignal: viable verdict but the live tape goes the
// OTHER way → no DRIFT signal (the strong-alignment gate works).
func TestNotAlignedNoDriftSignal(t *testing.T) {
	store := storage.NewMemoryStorage(5000)
	// Boom market but tape drifting UP while the verdict says DOWN.
	store.LoadMarketTicks("boom_1000_1s", makeTicks("boom_1000_1s", 200, func(i int) float64 {
		return 100.0 + 0.02*float64(i)
	}))

	cfg := types.SignalsConfig{
		Duration:             30,
		PollSeconds:          10,
		DecisionCacheSeconds: 120,
		DriftCooldownSeconds: 600,
		AlignmentLookback:    12,
		AlignmentMinRate:     0.65,
		SpikeEnabled:         false,
		MaxHistory:           300,
	}
	e := NewEngine(store, nil, cfg, testStrategyConfig(), []string{"boom_1000_1s"})
	e.decideFn = func(market string, duration int) predictor.Decision { return viableDecision("DOWN") }

	base := time.Now()
	e.nowFn = func() time.Time { return base }
	e.cycle()

	if n := len(e.History(0, TypeDrift)); n != 0 {
		t.Fatalf("expected no DRIFT signal when live tape disagrees, got %d", n)
	}
	st := e.Status()
	if len(st) == 1 && st[0].Aligned {
		t.Fatalf("status must report Aligned=false for a disagreeing tape: %+v", st)
	}
}

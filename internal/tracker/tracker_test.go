package tracker

import (
	"testing"
	"time"

	"otc-predictor/internal/storage"
	"otc-predictor/pkg/types"
)

func makeUptrendTicks(market string, count int) []types.Tick {
	ticks := make([]types.Tick, count)
	for i := 0; i < count; i++ {
		price := 100 + float64(i)*0.1
		ticks[i] = types.Tick{
			Market: market,
			Price:  price,
			Bid:    price - 0.05,
			Ask:    price + 0.05,
			Epoch:  int64(i),
		}
	}
	return ticks
}

// TestTrackerResolvesByTicks verifies the event-driven resolution:
// entry = first tick at/after signal close, exit = first tick at/after
// expiry, UP buys ask / exits bid, P/L = stake*payout on win.
func TestTrackerResolvesByTicks(t *testing.T) {
	ticks := makeUptrendTicks("testvol", 401)

	store := storage.NewMemoryStorage(5000)
	for _, tk := range ticks {
		store.AddTick(tk.Market, tk)
	}

	cfg := types.BacktestConfig{Stake: 10, PayoutRate: 0.85}
	tr := NewResultTracker(store, cfg, nil, nil)

	// Signal at candle close 305s (5s candles), duration 4s.
	signalEpoch := int64(305)
	tr.TrackPrediction(types.Prediction{
		ID:         "pred-1",
		Market:     "testvol",
		MarketType: "volatility",
		Direction:  "UP",
		Confidence: 0.7,
		Duration:   4,
	}, signalEpoch)

	// Feed every tick; resolution must happen exactly at the expiry tick.
	resolvedAt := int64(-1)
	for _, tk := range ticks {
		tr.OnTick(tk)
		if resolvedAt < 0 && len(store.GetResults("testvol")) > 0 {
			resolvedAt = tk.Epoch
		}
	}

	results := store.GetResults("testvol")
	if len(results) != 1 {
		t.Fatalf("results = %d, want 1", len(results))
	}
	r := results[0]

	if r.EntryEpoch != 305 || r.ExitEpoch != 309 {
		t.Fatalf("entry/exit epochs = %d/%d, want 305/309", r.EntryEpoch, r.ExitEpoch)
	}
	if resolvedAt != 309 {
		t.Fatalf("resolved at tick %d, want 309 (event-driven, not clock-driven)", resolvedAt)
	}

	wantEntry := 100 + 30.5 + 0.05 // ask at 305
	wantExit := 100 + 30.9 - 0.05  // bid at 309
	if r.EntryPrice != wantEntry || r.ExitPrice != wantExit {
		t.Fatalf("entry/exit = %v/%v, want %v/%v", r.EntryPrice, r.ExitPrice, wantEntry, wantExit)
	}
	if !r.Won || r.ProfitLoss != 8.5 {
		t.Fatalf("expected win +8.5, got won=%v pl=%v", r.Won, r.ProfitLoss)
	}
	if !r.SpreadUsed || r.PayoutRate != 0.85 || r.PayoutSource != "config_fallback" {
		t.Fatalf("spread/payout accounting wrong: spread=%v payout=%v source=%q", r.SpreadUsed, r.PayoutRate, r.PayoutSource)
	}
}

// TestTrackerDeduplicatesPerCandle: repeated calls for the same candle close
// must not create duplicate trades (dashboard polling scenario).
func TestTrackerDeduplicatesPerCandle(t *testing.T) {
	ticks := makeUptrendTicks("testvol", 401)
	store := storage.NewMemoryStorage(5000)
	for _, tk := range ticks {
		store.AddTick(tk.Market, tk)
	}

	tr := NewResultTracker(store, types.BacktestConfig{Stake: 10, PayoutRate: 0.85}, nil, nil)

	for i := 0; i < 5; i++ {
		tr.TrackPrediction(types.Prediction{
			ID:        "pred-dup",
			Market:    "testvol",
			Direction: "UP",
			Duration:  4,
		}, 305)
	}

	for _, tk := range ticks {
		tr.OnTick(tk)
	}

	if got := len(store.GetResults("testvol")); got != 1 {
		t.Fatalf("duplicate signals produced %d results, want 1", got)
	}
}

// TestTrackerDoesNotResolveByClock verifies resolution depends on tick arrival,
// not on wall-clock time: with no ticks fed, nothing resolves.
func TestTrackerDoesNotResolveByClock(t *testing.T) {
	ticks := makeUptrendTicks("testvol", 401)
	store := storage.NewMemoryStorage(5000)
	for _, tk := range ticks {
		store.AddTick(tk.Market, tk)
	}

	tr := NewResultTracker(store, types.BacktestConfig{Stake: 10, PayoutRate: 0.85}, nil, nil)
	tr.TrackPrediction(types.Prediction{
		ID:        "pred-clock",
		Market:    "testvol",
		Direction: "UP",
		Duration:  4,
	}, 305)

	// No OnTick calls at all -> the trade must remain pending.
	time.Sleep(50 * time.Millisecond)
	if got := len(store.GetResults("testvol")); got != 0 {
		t.Fatalf("trade resolved without ticks (%d results); resolution must be tick-driven", got)
	}
}

// TestRestoreAndResolveExpired simulates a restart: pendings loaded from the
// database are resolved against the restored tick history.
func TestRestoreAndResolveExpired(t *testing.T) {
	ticks := makeUptrendTicks("testvol", 401)
	store := storage.NewMemoryStorage(5000)
	for _, tk := range ticks {
		store.AddTick(tk.Market, tk)
	}

	tr := NewResultTracker(store, types.BacktestConfig{Stake: 10, PayoutRate: 0.85}, nil, nil)

	tr.RestorePendings([]types.PendingPrediction{
		{
			ID:           "restored-1",
			Market:       "testvol",
			Direction:    "UP",
			Duration:     4,
			SignalEpoch:  305,
			EntryEpoch:   305,
			EntryPrice:   100 + 30.5 + 0.05,
			ExpiryEpoch:  309,
			PayoutRate:   0.85,
			PayoutSource: "config_fallback",
		},
	})
	tr.ResolveExpiredOnStartup()

	results := store.GetResults("testvol")
	if len(results) != 1 {
		t.Fatalf("restored pendings resolved = %d, want 1", len(results))
	}
	if results[0].ExitEpoch != 309 || !results[0].Won {
		t.Fatalf("restored trade wrong: exit=%d won=%v", results[0].ExitEpoch, results[0].Won)
	}
}

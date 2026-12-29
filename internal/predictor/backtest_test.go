package predictor

import (
	"math"
	"testing"
	"time"

	"otc-predictor/internal/storage"
	"otc-predictor/pkg/types"
)

// scriptedStrategy returns a fixed prediction; it records the last tick epoch
// seen on every call so tests can assert there is no look-ahead.
type scriptedStrategy struct {
	direction   string
	confidence  float64
	calls       []int64 // epoch of the last candle tick seen per call
	maxLenCalls []int   // number of ticks passed per call
}

func (s *scriptedStrategy) GeneratePrediction(market string, ticks []types.Tick, duration int) types.Prediction {
	if len(ticks) > 0 {
		s.calls = append(s.calls, ticks[len(ticks)-1].Epoch)
		s.maxLenCalls = append(s.maxLenCalls, len(ticks))
	}
	return types.Prediction{
		Market:     market,
		Direction:  s.direction,
		Confidence: s.confidence,
		Duration:   duration,
	}
}

// makeUptrendTicks builds 1 tick/s with bid/ask spread: price = 100 + 0.1*epoch.
func makeUptrendTicks(market string, count int) []types.Tick {
	ticks := make([]types.Tick, count)
	for i := 0; i < count; i++ {
		price := 100 + float64(i)*0.1
		ticks[i] = types.Tick{
			Market:    market,
			Price:     price,
			Bid:       price - 0.05,
			Ask:       price + 0.05,
			Timestamp: time.Unix(int64(i), 0).UTC(),
			Epoch:     int64(i),
		}
	}
	return ticks
}

func newTestEngine(ticks []types.Tick, strat PredictionGenerator) *Engine {
	store := storage.NewMemoryStorage(len(ticks) + 10)
	for _, tk := range ticks {
		store.AddTick(tk.Market, tk)
	}
	return &Engine{
		storage:  store,
		strategy: strat,
		config: types.Config{
			Backtest: types.BacktestConfig{Stake: 10, PayoutRate: 0.85},
		},
		cache: make(map[string]*CachedPrediction),
	}
}

// duration 4s with 5s candles: every candle produces a non-overlapping trade.
func TestBacktestExecutionAndPL(t *testing.T) {
	strat := &scriptedStrategy{direction: "UP", confidence: 0.7}
	engine := newTestEngine(makeUptrendTicks("testvol", 401), strat)

	res := engine.Backtest("testvol", 4, 100)

	if res.TotalTrades == 0 {
		t.Fatalf("expected trades, got note: %s", res.Note)
	}
	// Candles 60..78 are fully evaluable (close+duration <= last tick 400).
	if res.TotalTrades != 19 {
		t.Fatalf("expected 19 trades, got %d", res.TotalTrades)
	}
	if res.Wins != 19 || res.Losses != 0 {
		t.Fatalf("uptrend should win all: wins=%d losses=%d", res.Wins, res.Losses)
	}
	if len(res.Trades) != 19 {
		t.Fatalf("returned trades = %d, want 19", len(res.Trades))
	}

	tr := res.Trades[0]
	// First trade: candle 60 closes at 305s, entry tick 305, exit tick 309.
	if tr.EntryTime.Unix() != 305 {
		t.Fatalf("entry epoch = %d, want 305", tr.EntryTime.Unix())
	}
	if tr.ExitTime.Unix() != 309 {
		t.Fatalf("exit epoch = %d, want 309", tr.ExitTime.Unix())
	}
	// UP buys at ask and exits at bid (real spread).
	wantEntry := 100 + 30.5 + 0.05 // ask at epoch 305
	wantExit := 100 + 30.9 - 0.05  // bid at epoch 309
	if math.Abs(tr.EntryPrice-wantEntry) > 1e-9 || math.Abs(tr.ExitPrice-wantExit) > 1e-9 {
		t.Fatalf("entry/exit = %v/%v, want %v/%v", tr.EntryPrice, tr.ExitPrice, wantEntry, wantExit)
	}
	if !tr.SpreadCost {
		t.Fatal("spread should be applied when bid/ask are available")
	}
	if tr.ProfitLoss != 8.5 {
		t.Fatalf("win P/L = %v, want 8.5 (stake 10 x payout 0.85)", tr.ProfitLoss)
	}
	if res.PayoutSource != "config_fallback" {
		t.Fatalf("payout source = %q, want config_fallback", res.PayoutSource)
	}
}

// No look-ahead: the strategy only ever sees candles up to the signal candle.
func TestBacktestNoLookahead(t *testing.T) {
	strat := &scriptedStrategy{direction: "UP", confidence: 0.7}
	engine := newTestEngine(makeUptrendTicks("testvol", 401), strat)

	engine.Backtest("testvol", 4, 100)

	if len(strat.calls) != 19 {
		t.Fatalf("strategy calls = %d, want 19", len(strat.calls))
	}
	for k, lastEpoch := range strat.calls {
		want := int64(60+k) * 5 // candle 60+k starts at 5*(60+k) seconds
		if lastEpoch != want {
			t.Fatalf("call %d saw last candle epoch %d, want %d (look-ahead?)", k, lastEpoch, want)
		}
	}
}

// Overlapping signals are skipped (one open trade per market).
func TestBacktestSkipsOverlaps(t *testing.T) {
	strat := &scriptedStrategy{direction: "UP", confidence: 0.7}
	engine := newTestEngine(makeUptrendTicks("testvol", 401), strat)

	// duration 6s > candle period 5s -> the next candle's entry precedes the
	// previous trade's exit, so most signals must be skipped.
	res := engine.Backtest("testvol", 6, 100)

	if res.SkippedOverlap == 0 {
		t.Fatalf("expected skipped overlaps, got %d (trades=%d)", res.SkippedOverlap, res.TotalTrades)
	}
}

// Baseline comparison must be computed and consistent.
func TestBacktestBaseline(t *testing.T) {
	strat := &scriptedStrategy{direction: "UP", confidence: 0.7}
	engine := newTestEngine(makeUptrendTicks("testvol", 401), strat)

	res := engine.Backtest("testvol", 4, 100)

	if res.BaselinePoints != 19 {
		t.Fatalf("baseline points = %d, want 19", res.BaselinePoints)
	}
	if res.BaselineAlwaysUpWins != 19 || res.BaselineAlwaysUpRate != 100 {
		t.Fatalf("always-UP baseline = %d/%v, want 19/100 in an uptrend", res.BaselineAlwaysUpWins, res.BaselineAlwaysUpRate)
	}
	if res.BaselineAlwaysDownWins != 0 {
		t.Fatalf("always-DOWN baseline should lose in an uptrend, got %d wins", res.BaselineAlwaysDownWins)
	}
}

// Wilson interval bounds and small-sample note.
func TestBacktestWilsonAndSampleNote(t *testing.T) {
	strat := &scriptedStrategy{direction: "UP", confidence: 0.7}
	engine := newTestEngine(makeUptrendTicks("testvol", 401), strat)

	res := engine.Backtest("testvol", 4, 100)

	if !(res.WinRateCILow >= 0 && res.WinRateCILow < 100 && res.WinRateCIHigh <= 100) {
		t.Fatalf("invalid Wilson CI: [%v, %v]", res.WinRateCILow, res.WinRateCIHigh)
	}
	if res.TotalTrades >= 30 && res.Note != "" {
		t.Fatalf("sample note should be empty with enough trades, got %q", res.Note)
	}

	// Small sample (3 trades): the note must warn about statistical power.
	small := newTestEngine(makeUptrendTicks("testvol", 320), &scriptedStrategy{direction: "UP", confidence: 0.7})
	resSmall := small.Backtest("testvol", 4, 100)
	if resSmall.TotalTrades != 3 {
		t.Fatalf("small sample trades = %d, want 3", resSmall.TotalTrades)
	}
	if resSmall.Note == "" {
		t.Fatal("expected small-sample note")
	}
}

// Insufficient data path.
func TestBacktestInsufficientData(t *testing.T) {
	engine := newTestEngine(makeUptrendTicks("testvol", 100), &scriptedStrategy{direction: "UP", confidence: 0.7})
	res := engine.Backtest("testvol", 4, 100)
	if res.TotalTrades != 0 || res.Note == "" {
		t.Fatalf("expected insufficient-data note, got trades=%d note=%q", res.TotalTrades, res.Note)
	}
}

// Walk-forward folds cover the evaluated range and sum to the totals.
func TestBacktestWalkforward(t *testing.T) {
	strat := &scriptedStrategy{direction: "UP", confidence: 0.7}
	engine := newTestEngine(makeUptrendTicks("testvol", 401), strat)

	res := engine.BacktestWalkforward("testvol", 4, 100, 3)

	if len(res.Walkforward) != 3 {
		t.Fatalf("folds = %d, want 3", len(res.Walkforward))
	}
	totalTrades, totalWins := 0, 0
	for _, f := range res.Walkforward {
		if f.Candles == 0 {
			t.Fatalf("fold %d has no candles", f.Fold)
		}
		totalTrades += f.Trades
		totalWins += f.Wins
	}
	if totalTrades != res.TotalTrades || totalWins != res.Wins {
		t.Fatalf("fold sums (%d/%d) != totals (%d/%d)", totalTrades, totalWins, res.TotalTrades, res.Wins)
	}
}

// Down direction uses bid entry / ask exit.
func TestBacktestDownDirectionSpread(t *testing.T) {
	strat := &scriptedStrategy{direction: "DOWN", confidence: 0.7}
	engine := newTestEngine(makeUptrendTicks("testvol", 401), strat)

	res := engine.Backtest("testvol", 4, 100)

	if res.TotalTrades == 0 {
		t.Fatalf("expected trades, note: %s", res.Note)
	}
	// Downtrend assumption violated: price rises, so DOWN must lose everywhere.
	if res.Wins != 0 {
		t.Fatalf("DOWN in uptrend should lose all, wins=%d", res.Wins)
	}
	tr := res.Trades[0]
	wantEntry := 100 + 30.5 - 0.05 // bid at epoch 305
	wantExit := 100 + 30.9 + 0.05  // ask at epoch 309
	if math.Abs(tr.EntryPrice-wantEntry) > 1e-9 || math.Abs(tr.ExitPrice-wantExit) > 1e-9 {
		t.Fatalf("DOWN entry/exit = %v/%v, want %v/%v", tr.EntryPrice, tr.ExitPrice, wantEntry, wantExit)
	}
	if tr.ProfitLoss != -10 {
		t.Fatalf("loss P/L = %v, want -10", tr.ProfitLoss)
	}
}

package persistence

import (
	"path/filepath"
	"testing"
	"time"

	"otc-predictor/pkg/types"
)

func openTestDB(t *testing.T) *DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(db.Stop)
	return db
}

func makeTicks(market string, count int) []types.Tick {
	ticks := make([]types.Tick, count)
	for i := 0; i < count; i++ {
		price := 100 + float64(i)*0.1
		ticks[i] = types.Tick{
			Market:     market,
			Price:      price,
			Bid:        price - 0.05,
			Ask:        price + 0.05,
			Timestamp:  time.Unix(int64(i), 0).UTC(),
			Epoch:      int64(i),
			ReceivedAt: time.Now().Unix(),
		}
	}
	return ticks
}

// waitForTicks polls until the persisted count matches or the timeout hits.
func waitForTicks(t *testing.T, db *DB, market string, want int) []types.Tick {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		ticks, err := db.LoadRecentTicks(market, want)
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		if len(ticks) >= want {
			return ticks
		}
		time.Sleep(50 * time.Millisecond)
	}
	ticks, _ := db.LoadRecentTicks(market, want)
	t.Fatalf("timeout waiting for %d ticks, got %d", want, len(ticks))
	return nil
}

func TestQueueFlushAndDedupe(t *testing.T) {
	db := openTestDB(t)

	ticks := makeTicks("testvol", 1200)
	for _, tk := range ticks {
		db.QueueTick(tk)
	}
	// Re-queue the same ticks: INSERT OR IGNORE must dedupe them.
	for _, tk := range ticks[:100] {
		db.QueueTick(tk)
	}

	got := waitForTicks(t, db, "testvol", 1200)
	if len(got) != 1200 {
		t.Fatalf("persisted ticks = %d, want 1200 (dedupe failed?)", len(got))
	}
	// Chronological order and values.
	if got[0].Epoch != 0 || got[1199].Epoch != 1199 {
		t.Fatalf("order wrong: first=%d last=%d", got[0].Epoch, got[1199].Epoch)
	}
	if got[600].Price != ticks[600].Price || got[600].Bid != ticks[600].Bid || got[600].Ask != ticks[600].Ask {
		t.Fatal("tick values not preserved")
	}
}

func TestPendingsLifecycle(t *testing.T) {
	db := openTestDB(t)

	p := &types.PendingPrediction{
		ID:           "p1",
		Market:       "testvol",
		MarketType:   "volatility",
		Direction:    "UP",
		Duration:     60,
		Confidence:   0.7,
		SignalEpoch:  1000,
		EntryEpoch:   1001,
		EntryPrice:   100.1,
		ExpiryEpoch:  1061,
		PayoutRate:   0.85,
		PayoutSource: "config_fallback",
	}
	if err := db.SavePending(p); err != nil {
		t.Fatalf("save pending: %v", err)
	}

	pendings, err := db.LoadOpenPendings()
	if err != nil {
		t.Fatalf("load pendings: %v", err)
	}
	if len(pendings) != 1 || pendings[0].ID != "p1" || pendings[0].ExpiryEpoch != 1061 {
		t.Fatalf("loaded pendings wrong: %+v", pendings)
	}

	if err := db.DeletePending("p1"); err != nil {
		t.Fatalf("delete pending: %v", err)
	}
	pendings, _ = db.LoadOpenPendings()
	if len(pendings) != 0 {
		t.Fatalf("pending not deleted: %d remain", len(pendings))
	}
}

func TestResultsLifecycle(t *testing.T) {
	db := openTestDB(t)

	r := types.TradeResult{
		PredictionID: "r1",
		Market:       "testvol",
		MarketType:   "volatility",
		Direction:    "UP",
		EntryPrice:   100,
		ExitPrice:    101,
		EntryEpoch:   1000,
		ExitEpoch:    1060,
		SpreadUsed:   true,
		PayoutRate:   0.85,
		PayoutSource: "deriv_proposal",
		Duration:     60,
		Confidence:   0.7,
		Won:          true,
		ProfitLoss:   8.5,
		PriceChange:  1,
	}
	if err := db.SaveResult(r); err != nil {
		t.Fatalf("save result: %v", err)
	}

	all, err := db.LoadAllResults(0)
	if err != nil {
		t.Fatalf("load results: %v", err)
	}
	got := all["testvol"]
	if len(got) != 1 {
		t.Fatalf("results = %d, want 1", len(got))
	}
	if !got[0].Won || !got[0].SpreadUsed || got[0].PayoutSource != "deriv_proposal" {
		t.Fatalf("result fields not preserved: %+v", got[0])
	}
}

func TestCandlesUpsertAndLoad(t *testing.T) {
	db := openTestDB(t)

	candles := []types.Candle{
		{Market: "testvol", Open: 1, High: 2, Low: 0.5, Close: 1.5, Volume: 5, Timestamp: time.Unix(0, 0).UTC()},
		{Market: "testvol", Open: 2, High: 3, Low: 1.5, Close: 2.5, Volume: 5, Timestamp: time.Unix(60, 0).UTC()},
	}
	if err := db.UpsertCandles("testvol", 60, candles); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	// Upsert again with a corrected close: conflict path must update.
	candles[1].Close = 9.9
	if err := db.UpsertCandles("testvol", 60, candles); err != nil {
		t.Fatalf("upsert again: %v", err)
	}

	loaded, err := db.LoadCandles("testvol", 60, 0)
	if err != nil {
		t.Fatalf("load candles: %v", err)
	}
	if len(loaded) != 2 {
		t.Fatalf("candles = %d, want 2", len(loaded))
	}
	if loaded[1].Close != 9.9 {
		t.Fatalf("upsert did not update close: %v", loaded[1].Close)
	}
}

func TestPrune(t *testing.T) {
	db := openTestDB(t)

	for _, tk := range makeTicks("testvol", 10) {
		db.QueueTick(tk)
	}
	waitForTicks(t, db, "testvol", 10)

	if err := db.SaveResult(types.TradeResult{PredictionID: "old", Market: "testvol", EntryEpoch: 1, ExitEpoch: 2}); err != nil {
		t.Fatalf("save: %v", err)
	}

	// Cutoff in the future: everything older must be deleted.
	future := time.Now().Unix() + 10
	dt, dc, dr, err := db.Prune(future, future, future)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if dt != 10 || dr != 1 {
		t.Fatalf("pruned ticks=%d results=%d, want 10/1", dt, dr)
	}
	if dc != 0 {
		t.Fatalf("pruned candles=%d, want 0", dc)
	}

	left, _ := db.LoadRecentTicks("testvol", 100)
	if len(left) != 0 {
		t.Fatalf("ticks remain after prune: %d", len(left))
	}
}

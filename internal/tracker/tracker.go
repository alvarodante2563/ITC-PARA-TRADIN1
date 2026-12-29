// Package tracker resolves prediction outcomes event-driven: a trade is
// entered and exited using real tick epochs and bid/ask prices, mirroring the
// historical backtest semantics exactly (no look-ahead, no local clock).
package tracker

import (
	"fmt"
	"log"
	"strings"
	"sync"

	"otc-predictor/internal/payout"
	"otc-predictor/internal/persistence"
	"otc-predictor/internal/storage"
	"otc-predictor/pkg/types"
)

// ResultTracker tracks prediction outcomes using tick-driven resolution.
type ResultTracker struct {
	storage        *storage.MemoryStorage
	db             *persistence.DB // optional durability
	payoutProvider *payout.Provider
	stake          float64
	fallbackPayout float64

	mu       sync.Mutex
	pendings map[string]*types.PendingPrediction // id -> pending
	byMarket map[string][]string                 // market -> pending ids (oldest first)
	lastSig  map[string]int64                    // "market|duration" -> last tracked signal epoch
}

// NewResultTracker creates a result tracker. db and pay may be nil (disables
// persistence / real payouts respectively).
func NewResultTracker(store *storage.MemoryStorage, cfg types.BacktestConfig, db *persistence.DB, pay *payout.Provider) *ResultTracker {
	stake := cfg.Stake
	if stake <= 0 {
		stake = 10
	}
	fallback := cfg.PayoutRate
	if fallback <= 0 || fallback >= 1 {
		fallback = 0.85
	}
	return &ResultTracker{
		storage:        store,
		db:             db,
		payoutProvider: pay,
		stake:          stake,
		fallbackPayout: fallback,
		pendings:       make(map[string]*types.PendingPrediction),
		byMarket:       make(map[string][]string),
		lastSig:        make(map[string]int64),
	}
}

// TrackPrediction registers a prediction for resolution once its expiry tick
// arrives. signalEpoch is the candle-close epoch the signal belongs to;
// repeated signals for the same candle are ignored (dedupe key).
func (t *ResultTracker) TrackPrediction(pred types.Prediction, signalEpoch int64) {
	if pred.Direction == "NONE" || signalEpoch <= 0 {
		return
	}

	market := strings.Clone(pred.Market)
	key := fmt.Sprintf("%s|%d", market, pred.Duration)

	t.mu.Lock()
	if last, ok := t.lastSig[key]; ok && last >= signalEpoch {
		t.mu.Unlock()
		return // duplicate signal for the same candle
	}
	t.lastSig[key] = signalEpoch
	t.mu.Unlock()

	// Entry = first tick at/after the signal close (same rule as backtest).
	// If the confirming tick has not arrived yet (the signal just closed),
	// the pending is registered with EntryEpoch=0 and OnTick fills the entry
	// when the first qualifying tick shows up.
	pending := &types.PendingPrediction{
		ID:           pred.ID,
		Market:       market,
		MarketType:   strings.Clone(pred.MarketType),
		Direction:    pred.Direction,
		Duration:     pred.Duration,
		Confidence:   pred.Confidence,
		SignalEpoch:  signalEpoch,
		PayoutRate:   t.fallbackPayout,
		PayoutSource: payout.SourceConfig,
	}

	if entryTick, ok := t.storage.FindFirstTickAtOrAfter(market, signalEpoch); ok {
		entryPrice, entryBid, entryAsk, _ := executionPrices(entryTick, pred.Direction)
		if entryPrice > 0 {
			pending.EntryEpoch = entryTick.Epoch
			pending.EntryPrice = entryPrice
			pending.EntryBid = entryBid
			pending.EntryAsk = entryAsk
			pending.ExpiryEpoch = entryTick.Epoch + int64(pred.Duration)
			pending.EntryTime = entryTick.Timestamp
		}
	}

	if t.payoutProvider != nil {
		pending.PayoutRate, pending.PayoutSource = t.payoutProvider.RateFor(market, pred.Duration)
	}

	t.mu.Lock()
	t.pendings[pending.ID] = pending
	t.byMarket[market] = append(t.byMarket[market], pending.ID)
	t.mu.Unlock()

	if t.db != nil {
		if err := t.db.SavePending(pending); err != nil {
			log.Printf("⚠️ tracker: persist pending: %v", err)
		}
	}
}

// OnTick resolves any trade of this market whose expiry tick has arrived.
// It is called by the collector for every incoming tick.
func (t *ResultTracker) OnTick(tick types.Tick) {
	t.mu.Lock()
	ids := t.byMarket[tick.Market]
	if len(ids) == 0 {
		t.mu.Unlock()
		return
	}
	idsCopy := make([]string, len(ids))
	copy(idsCopy, ids)
	t.mu.Unlock()

	for _, id := range idsCopy {
		t.mu.Lock()
		pending, exists := t.pendings[id]
		t.mu.Unlock()
		if !exists {
			continue
		}

		// Late entry: pending created before any tick at/after the signal close.
		if pending.EntryEpoch == 0 && tick.Epoch >= pending.SignalEpoch {
			entryPrice, entryBid, entryAsk, spreadUsed := executionPrices(tick, pending.Direction)
			if entryPrice <= 0 {
				continue
			}
			t.mu.Lock()
			pending.EntryEpoch = tick.Epoch
			pending.EntryPrice = entryPrice
			pending.EntryBid = entryBid
			pending.EntryAsk = entryAsk
			pending.ExpiryEpoch = tick.Epoch + int64(pending.Duration)
			pending.EntryTime = tick.Timestamp
			t.mu.Unlock()
			_ = spreadUsed
			if t.db != nil {
				if err := t.db.SavePending(pending); err != nil {
					log.Printf("⚠️ tracker: persist pending entry: %v", err)
				}
			}
			continue
		}

		if pending.EntryEpoch > 0 && tick.Epoch >= pending.ExpiryEpoch {
			t.resolve(pending)
		}
	}
}

// resolve closes a pending trade using the first tick at/after its expiry.
func (t *ResultTracker) resolve(pending *types.PendingPrediction) {
	exitTick, ok := t.storage.FindFirstTickAtOrAfter(pending.Market, pending.ExpiryEpoch)
	if !ok {
		return
	}

	_, _, _, spreadUsed := executionPrices(exitTick, pending.Direction)
	exitPrice := exitTick.Price
	if spreadUsed {
		if pending.Direction == "UP" {
			exitPrice = exitTick.Bid
		} else {
			exitPrice = exitTick.Ask
		}
	}

	won := false
	if pending.Direction == "UP" && exitPrice > pending.EntryPrice {
		won = true
	} else if pending.Direction == "DOWN" && exitPrice < pending.EntryPrice {
		won = true
	}

	profitLoss := -t.stake
	if won {
		profitLoss = t.stake * pending.PayoutRate
	}

	result := types.TradeResult{
		PredictionID: pending.ID,
		Market:       pending.Market,
		MarketType:   pending.MarketType,
		Direction:    pending.Direction,
		EntryPrice:   pending.EntryPrice,
		ExitPrice:    exitPrice,
		EntryEpoch:   pending.EntryEpoch,
		ExitEpoch:    exitTick.Epoch,
		EntryBid:     pending.EntryBid,
		EntryAsk:     pending.EntryAsk,
		ExitBid:      exitTick.Bid,
		ExitAsk:      exitTick.Ask,
		SpreadUsed:   spreadUsed,
		PayoutRate:   pending.PayoutRate,
		PayoutSource: pending.PayoutSource,
		EntryTime:    pending.EntryTime,
		ExitTime:     exitTick.Timestamp,
		Duration:     pending.Duration,
		Confidence:   pending.Confidence,
		Won:          won,
		ProfitLoss:   profitLoss,
		PriceChange:  exitTick.Price - pending.EntryPrice,
	}

	t.storage.StoreResult(result)

	t.mu.Lock()
	delete(t.pendings, pending.ID)
	ids := t.byMarket[pending.Market]
	for i, id := range ids {
		if id == pending.ID {
			t.byMarket[pending.Market] = append(ids[:i], ids[i+1:]...)
			break
		}
	}
	if len(t.byMarket[pending.Market]) == 0 {
		delete(t.byMarket, pending.Market)
	}
	t.mu.Unlock()

	if t.db != nil {
		if err := t.db.DeletePending(pending.ID); err != nil {
			log.Printf("⚠️ tracker: delete pending: %v", err)
		}
		if err := t.db.SaveResult(result); err != nil {
			log.Printf("⚠️ tracker: persist result: %v", err)
		}
	}

	status := "❌ LOSS"
	if won {
		status = "✅ WIN"
	}
	log.Printf("%s | %s %s | Entry: %.5f (ep=%d) → Exit: %.5f (ep=%d) | Conf: %.1f%% | Payout: %.0f%% (%s) | P/L: $%.2f",
		status, pending.Market, pending.Direction,
		pending.EntryPrice, pending.EntryEpoch, exitPrice, exitTick.Epoch,
		pending.Confidence*100, pending.PayoutRate*100, pending.PayoutSource, profitLoss)

	t.UpdateStats(pending.Market)
}

// executionPrices returns the tradeable entry price for a direction using
// bid/ask when available (UP buys ask, DOWN buys bid).
func executionPrices(tick types.Tick, direction string) (price, bid, ask float64, spreadUsed bool) {
	bid, ask = tick.Bid, tick.Ask
	spreadUsed = bid > 0 && ask > 0 && bid <= ask

	if spreadUsed {
		if direction == "UP" {
			return ask, bid, ask, true
		}
		return bid, bid, ask, true
	}
	return tick.Price, bid, ask, false
}

// RestorePendings re-registers pendings loaded from SQLite at startup.
func (t *ResultTracker) RestorePendings(pendings []types.PendingPrediction) {
	if len(pendings) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range pendings {
		p := pendings[i]
		if _, exists := t.pendings[p.ID]; exists {
			continue
		}
		t.pendings[p.ID] = &p
		t.byMarket[p.Market] = append(t.byMarket[p.Market], p.ID)
	}
}

// ResolveExpiredOnStartup resolves restored pendings whose expiry already
// passed according to the tick history loaded at startup.
func (t *ResultTracker) ResolveExpiredOnStartup() {
	t.mu.Lock()
	markets := make([]string, 0, len(t.byMarket))
	for market := range t.byMarket {
		markets = append(markets, market)
	}
	t.mu.Unlock()

	resolved := 0
	for _, market := range markets {
		lastEpoch := t.storage.GetLatestEpoch(market)
		if lastEpoch == 0 {
			continue
		}

		t.mu.Lock()
		ids := append([]string{}, t.byMarket[market]...)
		t.mu.Unlock()

		for _, id := range ids {
			t.mu.Lock()
			pending, exists := t.pendings[id]
			t.mu.Unlock()
			if !exists || pending.ExpiryEpoch <= 0 || pending.ExpiryEpoch > lastEpoch {
				continue
			}
			t.resolve(pending)
			resolved++
		}
	}

	if resolved > 0 {
		log.Printf("🔄 tracker: resolved %d pending trades restored from database", resolved)
	}
}

// UpdateStats calculates and updates statistics for a market
func (t *ResultTracker) UpdateStats(market string) {
	results := t.storage.GetResults(market)

	if len(results) == 0 {
		return
	}

	wins := 0
	totalPL := 0.0
	totalConfidence := 0.0
	currentStreak := 0
	bestStreak := 0
	tempStreak := 0

	for i, result := range results {
		if result.Won {
			wins++
			tempStreak++
			if tempStreak > bestStreak {
				bestStreak = tempStreak
			}
		} else {
			tempStreak = 0
		}

		totalPL += result.ProfitLoss
		totalConfidence += result.Confidence

		if i == len(results)-1 {
			currentStreak = tempStreak
		}
	}

	winRate := float64(wins) / float64(len(results)) * 100
	avgConfidence := totalConfidence / float64(len(results))

	recentCount := 20
	if len(results) < recentCount {
		recentCount = len(results)
	}
	recentTrades := results[len(results)-recentCount:]

	marketType := ""
	if mt := results[len(results)-1].MarketType; mt != "" {
		marketType = mt
	}

	stats := types.Stats{
		Market:          market,
		MarketType:      marketType,
		TotalTrades:     len(results),
		Wins:            wins,
		Losses:          len(results) - wins,
		WinRate:         winRate,
		TotalProfitLoss: totalPL,
		AvgConfidence:   avgConfidence,
		BestStreak:      bestStreak,
		CurrentStreak:   currentStreak,
		RecentTrades:    recentTrades,
	}

	t.storage.UpdateStats(market, stats)
}

// CalculateAllStats updates stats for all markets
func (t *ResultTracker) CalculateAllStats() {
	allResults := t.storage.GetAllResults()
	for market := range allResults {
		t.UpdateStats(market)
	}
}

// GetPerformanceSummary returns overall performance
func (t *ResultTracker) GetPerformanceSummary() string {
	allStats := t.storage.GetAllStats()

	if len(allStats) == 0 {
		return "No trades yet"
	}

	totalTrades := 0
	totalWins := 0
	totalPL := 0.0

	summary := "\n" + strings.Repeat("=", 60) + "\n"
	summary += "📊 PERFORMANCE SUMMARY\n"
	summary += strings.Repeat("=", 60) + "\n\n"

	for market, stats := range allStats {
		if stats.TotalTrades == 0 {
			continue
		}

		totalTrades += stats.TotalTrades
		totalWins += stats.Wins
		totalPL += stats.TotalProfitLoss

		summary += fmt.Sprintf("%-20s | Trades: %3d | Win Rate: %5.1f%% | P/L: $%7.2f | Streak: %d\n",
			market, stats.TotalTrades, stats.WinRate, stats.TotalProfitLoss, stats.CurrentStreak)
	}

	summary += "\n" + strings.Repeat("-", 60) + "\n"

	overallWinRate := 0.0
	if totalTrades > 0 {
		overallWinRate = float64(totalWins) / float64(totalTrades) * 100
	}

	summary += fmt.Sprintf("OVERALL              | Trades: %3d | Win Rate: %5.1f%% | P/L: $%7.2f\n",
		totalTrades, overallWinRate, totalPL)
	summary += strings.Repeat("=", 60) + "\n"

	return summary
}

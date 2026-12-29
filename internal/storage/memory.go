package storage

import (
	"math"
	"otc-predictor/pkg/types"
	"sync"
	"time"
)

// MemoryStorage stores all data in memory
type MemoryStorage struct {
	markets     map[string]*types.MarketData
	predictions map[string][]types.Prediction
	results     map[string][]types.TradeResult
	pending     map[string]*types.PendingPrediction
	stats       map[string]*types.Stats
	mu          sync.RWMutex
	maxTicks    int

	// feedSkew is an EMA estimate of (local receive time - exchange event
	// time) in seconds. Feeds may run behind (or ahead of) the local clock;
	// all freshness calculations subtract this skew so "stale" alerts compare
	// like with like.
	feedSkew float64
}

// NewMemoryStorage creates a new memory storage
func NewMemoryStorage(maxTicks int) *MemoryStorage {
	if maxTicks <= 0 {
		maxTicks = 50000
	}
	return &MemoryStorage{
		markets:     make(map[string]*types.MarketData),
		predictions: make(map[string][]types.Prediction),
		results:     make(map[string][]types.TradeResult),
		pending:     make(map[string]*types.PendingPrediction),
		stats:       make(map[string]*types.Stats),
		maxTicks:    maxTicks,
	}
}

// AddTick adds a new tick to market data
func (s *MemoryStorage) AddTick(market string, tick types.Tick) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.markets[market] == nil {
		s.markets[market] = &types.MarketData{
			Market:   market,
			Ticks:    []types.Tick{},
			IsActive: true,
		}
	}

	md := s.markets[market]
	md.Ticks = append(md.Ticks, tick)
	md.LastUpdate = tick.Timestamp

	// Keep only the last N ticks. Copy in place to avoid holding a growing
	// backing array (which used to leak memory) and to keep trimming O(N).
	if len(md.Ticks) > s.maxTicks {
		n := len(md.Ticks) - s.maxTicks
		copy(md.Ticks, md.Ticks[n:])
		md.Ticks = md.Ticks[:s.maxTicks]
	}
}

// GetTicks returns a safe copy of the last N ticks for a market
func (s *MemoryStorage) GetTicks(market string, n int) []types.Tick {
	s.mu.RLock()
	defer s.mu.RUnlock()

	marketData, exists := s.markets[market]
	if !exists || len(marketData.Ticks) == 0 {
		return []types.Tick{}
	}

	ticks := marketData.Ticks
	if len(ticks) > n {
		ticks = ticks[len(ticks)-n:]
	}
	out := make([]types.Tick, len(ticks))
	copy(out, ticks)
	return out
}

// GetAllTicks returns a safe snapshot copy of all ticks for a market.
// A copy is required because ticks keep being appended/trimmed concurrently.
func (s *MemoryStorage) GetAllTicks(market string) []types.Tick {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if marketData, exists := s.markets[market]; exists {
		out := make([]types.Tick, len(marketData.Ticks))
		copy(out, marketData.Ticks)
		return out
	}

	return []types.Tick{}
}

// GetLatestPrice returns the most recent price
func (s *MemoryStorage) GetLatestPrice(market string) float64 {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if marketData, exists := s.markets[market]; exists && len(marketData.Ticks) > 0 {
		return marketData.Ticks[len(marketData.Ticks)-1].Price
	}

	return 0
}

// GetLatestEpoch returns the epoch of the most recent tick (0 if none).
func (s *MemoryStorage) GetLatestEpoch(market string) int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if marketData, exists := s.markets[market]; exists && len(marketData.Ticks) > 0 {
		return marketData.Ticks[len(marketData.Ticks)-1].Epoch
	}

	return 0
}

// FindFirstTickAtOrAfter returns the first tick whose epoch is >= the given
// epoch. Ticks are appended in arrival order (epoch is monotonic in practice);
// the scan walks backwards from the end, so it is O(gap) rather than O(n).
// Returns (tick, false) when no tick satisfies the condition.
func (s *MemoryStorage) FindFirstTickAtOrAfter(market string, epoch int64) (types.Tick, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	marketData, exists := s.markets[market]
	if !exists || len(marketData.Ticks) == 0 {
		return types.Tick{}, false
	}

	ticks := marketData.Ticks
	// Walk backwards while epoch is still >= target; stop at the first older one.
	for i := len(ticks) - 1; i >= 0; i-- {
		if ticks[i].Epoch < epoch {
			if i+1 < len(ticks) {
				return ticks[i+1], true
			}
			// Every tick is older than the target.
			return types.Tick{}, false
		}
	}
	return ticks[0], true
}

// RecordFeedReceipt updates the feed clock-skew estimate from a received tick.
// Samples outside ±1h are ignored as garbage.
func (s *MemoryStorage) RecordFeedReceipt(receivedAt, epoch int64) {
	if receivedAt <= 0 || epoch <= 0 {
		return
	}
	sample := float64(receivedAt - epoch)
	if sample < -3600 || sample > 3600 {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.feedSkew == 0 {
		s.feedSkew = sample
	} else {
		s.feedSkew = 0.95*s.feedSkew + 0.05*sample
	}
}

// GetFeedSkew returns the estimated feed clock skew in seconds
// (local time - exchange event time).
func (s *MemoryStorage) GetFeedSkew() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return int64(math.Round(s.feedSkew))
}

// FeedNow returns the current time expressed in exchange event time
// (local now corrected by the feed skew).
func (s *MemoryStorage) FeedNow() int64 {
	return time.Now().Unix() - s.GetFeedSkew()
}

// LoadMarketTicks replaces the tick history of a market (used to warm up from
// SQLite at startup). The slice is copied and trimmed to maxTicks.
func (s *MemoryStorage) LoadMarketTicks(market string, ticks []types.Tick) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(ticks) == 0 {
		return
	}
	if len(ticks) > s.maxTicks {
		ticks = ticks[len(ticks)-s.maxTicks:]
	}

	cp := make([]types.Tick, len(ticks))
	copy(cp, ticks)

	if s.markets[market] == nil {
		s.markets[market] = &types.MarketData{Market: market}
	}
	s.markets[market].Ticks = cp
	s.markets[market].LastUpdate = cp[len(cp)-1].Timestamp
	s.markets[market].IsActive = true
}

// StorePrediction stores a prediction
func (s *MemoryStorage) StorePrediction(pred types.Prediction) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.predictions[pred.Market] = append(s.predictions[pred.Market], pred)
}

// StorePendingPrediction stores a pending prediction
func (s *MemoryStorage) StorePendingPrediction(pending *types.PendingPrediction) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.pending[pending.ID] = pending
}

// GetPendingPrediction retrieves a pending prediction
func (s *MemoryStorage) GetPendingPrediction(id string) (*types.PendingPrediction, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	pending, exists := s.pending[id]
	return pending, exists
}

// RemovePendingPrediction removes a pending prediction
func (s *MemoryStorage) RemovePendingPrediction(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.pending, id)
}

// maxInMemoryResults caps how many trade results are kept per market in RAM.
// The durable copy lives in SQLite; this only bounds the hot in-memory copy.
const maxInMemoryResults = 5000

// StoreResult stores a trade result
func (s *MemoryStorage) StoreResult(result types.TradeResult) {
	s.mu.Lock()
	defer s.mu.Unlock()

	results := append(s.results[result.Market], result)
	if len(results) > maxInMemoryResults {
		results = results[len(results)-maxInMemoryResults:]
	}
	s.results[result.Market] = results
}

// LoadResults replaces the in-memory results of a market (startup rebuild).
func (s *MemoryStorage) LoadResults(market string, results []types.TradeResult) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(results) > maxInMemoryResults {
		results = results[len(results)-maxInMemoryResults:]
	}
	s.results[market] = append([]types.TradeResult{}, results...)
}

// GetResults returns a safe copy of all results for a market
func (s *MemoryStorage) GetResults(market string) []types.TradeResult {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if results, exists := s.results[market]; exists {
		out := make([]types.TradeResult, len(results))
		copy(out, results)
		return out
	}

	return []types.TradeResult{}
}

// GetAllResults returns results for all markets
func (s *MemoryStorage) GetAllResults() map[string][]types.TradeResult {
	s.mu.RLock()
	defer s.mu.RUnlock()

	allResults := make(map[string][]types.TradeResult)
	for market, results := range s.results {
		allResults[market] = append([]types.TradeResult{}, results...)
	}

	return allResults
}

// UpdateStats updates statistics for a market
func (s *MemoryStorage) UpdateStats(market string, stats types.Stats) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.stats[market] = &stats
}

// GetStats returns statistics for a market
func (s *MemoryStorage) GetStats(market string) *types.Stats {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if stats, exists := s.stats[market]; exists {
		return stats
	}

	return &types.Stats{
		Market:      market,
		LastUpdated: time.Now(),
	}
}

// GetAllStats returns statistics for all markets
func (s *MemoryStorage) GetAllStats() map[string]*types.Stats {
	s.mu.RLock()
	defer s.mu.RUnlock()

	allStats := make(map[string]*types.Stats)
	for market, stats := range s.stats {
		statsCopy := *stats
		allStats[market] = &statsCopy
	}

	return allStats
}

// GetActiveMarkets returns list of active markets
func (s *MemoryStorage) GetActiveMarkets() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	markets := []string{}
	for market, data := range s.markets {
		if data.IsActive && len(data.Ticks) > 0 {
			markets = append(markets, market)
		}
	}

	return markets
}

// GetTickCount returns number of ticks for a market
func (s *MemoryStorage) GetTickCount(market string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if marketData, exists := s.markets[market]; exists {
		return len(marketData.Ticks)
	}

	return 0
}

// Cleanup removes old data
func (s *MemoryStorage) Cleanup(keepHours int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cutoff := time.Now().Add(-time.Duration(keepHours) * time.Hour)

	// Clean old predictions
	for market := range s.predictions {
		filtered := []types.Prediction{}
		for _, pred := range s.predictions[market] {
			if pred.Timestamp.After(cutoff) {
				filtered = append(filtered, pred)
			}
		}
		s.predictions[market] = filtered
	}
}

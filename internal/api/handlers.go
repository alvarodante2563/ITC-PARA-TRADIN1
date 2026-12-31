package api

import (
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"otc-predictor/internal/persistence"
	"otc-predictor/internal/predictor"
	"otc-predictor/internal/signals"
	"otc-predictor/internal/storage"
	"otc-predictor/internal/tracker"
	"otc-predictor/pkg/types"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/websocket/v2"
)

// staleTickSeconds is how long a market may go without a tick before it is
// considered stale (forex ticks are sparse outside peak sessions).
const staleTickSeconds = 150

// Handler handles HTTP requests
type Handler struct {
	engine  *predictor.Engine
	storage *storage.MemoryStorage
	tracker *tracker.ResultTracker
	db      *persistence.DB // optional (nil = persistence disabled)
	sigEng  *signals.Engine // optional (nil = signal agent disabled)

	// 🔧 PERFORMANCE: Cache for batch analysis
	analysisCache map[string]*CachedAnalysis
	cacheMu       sync.RWMutex
	cacheExpiry   time.Duration
	lastCleanup   time.Time

	// Backtest result cache (backtests are CPU-heavy; serve repeats cheaply)
	backtestCache   map[string]*CachedBacktest
	backtestCacheMu sync.Mutex
}

// CachedBacktest is a cached backtest response.
type CachedBacktest struct {
	Result    predictor.BacktestResult
	Timestamp time.Time
}

// SetDB attaches the persistence layer (optional) for metrics endpoints.
func (h *Handler) SetDB(db *persistence.DB) { h.db = db }

// SetSignalEngine attaches the Boom & Crash signal agent (optional).
func (h *Handler) SetSignalEngine(se *signals.Engine) { h.sigEng = se }

// GetSignals handles GET /signals — the signal agent's live state:
// recent signals (DRIFT validated / SPIKE experimental) + per-market status.
func (h *Handler) GetSignals(c *fiber.Ctx) error {
	if h.sigEng == nil {
		return c.Status(503).JSON(fiber.Map{"error": "agente de señales desactivado (signals.enabled=false)"})
	}
	limit, _ := strconv.Atoi(c.Query("limit", "100"))
	typ := strings.Clone(c.Query("type", ""))
	if typ != "" {
		typ = strings.ToUpper(typ)
		if typ != signals.TypeDrift && typ != signals.TypeSpike {
			return c.Status(400).JSON(fiber.Map{"error": "type debe ser DRIFT o SPIKE"})
		}
	}
	return c.JSON(fiber.Map{
		"enabled":    true,
		"markets":    h.sigEng.Markets(),
		"duration":   h.sigEng.Duration(),
		"signals":    h.sigEng.History(limit, typ),
		"status":     h.sigEng.Status(),
		"updated_at": time.Now().UTC(),
	})
}

// GetSignalHistory handles GET /signals/history?limit=N&type=DRIFT|SPIKE —
// signal history only (newest first).
func (h *Handler) GetSignalHistory(c *fiber.Ctx) error {
	if h.sigEng == nil {
		return c.Status(503).JSON(fiber.Map{"error": "agente de señales desactivado (signals.enabled=false)"})
	}
	limit, _ := strconv.Atoi(c.Query("limit", "100"))
	if limit < 1 {
		limit = 100
	}
	if limit > 300 {
		limit = 300
	}
	typ := strings.Clone(c.Query("type", ""))
	if typ != "" {
		typ = strings.ToUpper(typ)
		if typ != signals.TypeDrift && typ != signals.TypeSpike {
			return c.Status(400).JSON(fiber.Map{"error": "type debe ser DRIFT o SPIKE"})
		}
	}
	history := h.sigEng.History(limit, typ)
	return c.JSON(fiber.Map{
		"signals":    history,
		"count":      len(history),
		"updated_at": time.Now().UTC(),
	})
}

// 🔧 PERFORMANCE: Cache entry for market analysis
type CachedAnalysis struct {
	Market    string
	Analysis  MarketOpportunity
	Timestamp time.Time
	IsActive  bool
}

// 🔧 PERFORMANCE: Batch result cache
type BatchAnalysisCache struct {
	Results      map[string]MarketOpportunity
	Timestamp    time.Time
	Duration     int
	Mode         string
	TotalMarkets int
}

// NewHandler creates a new API handler
func NewHandler(engine *predictor.Engine, storage *storage.MemoryStorage, tracker *tracker.ResultTracker) *Handler {
	return &Handler{
		engine:        engine,
		storage:       storage,
		tracker:       tracker,
		analysisCache: make(map[string]*CachedAnalysis),
		cacheExpiry:   30 * time.Second, // Cache for 30 seconds
		lastCleanup:   time.Now(),
		backtestCache: make(map[string]*CachedBacktest),
	}
}

// 🔧 PERFORMANCE: Cleanup expired cache entries
func (h *Handler) cleanupCache() {
	h.cacheMu.Lock()
	defer h.cacheMu.Unlock()

	now := time.Now()
	for key, cached := range h.analysisCache {
		if now.Sub(cached.Timestamp) > h.cacheExpiry {
			delete(h.analysisCache, key)
		}
	}
	h.lastCleanup = now
}

// 🔧 PERFORMANCE: Get cached analysis or compute new one
func (h *Handler) getCachedAnalysis(market string, duration int) *MarketOpportunity {
	h.cleanupCache()

	h.cacheMu.RLock()
	defer h.cacheMu.RUnlock()

	cacheKey := fmt.Sprintf("%s-%d", market, duration)
	if cached := h.analysisCache[cacheKey]; cached != nil && cached.IsActive {
		if time.Since(cached.Timestamp) < h.cacheExpiry {
			return &cached.Analysis
		}
	}
	return nil
}

// 🔧 PERFORMANCE: Store analysis in cache
func (h *Handler) storeAnalysis(market string, duration int, analysis MarketOpportunity) {
	h.cacheMu.Lock()
	defer h.cacheMu.Unlock()

	cacheKey := fmt.Sprintf("%s-%d", market, duration)
	h.analysisCache[cacheKey] = &CachedAnalysis{
		Market:    market,
		Analysis:  analysis,
		Timestamp: time.Now(),
		IsActive:  true,
	}
}

// MarketOpportunity represents a trading opportunity with quality score
type MarketOpportunity struct {
	Market       string    `json:"market"`
	MarketType   string    `json:"market_type"`
	Direction    string    `json:"direction"`
	Confidence   float64   `json:"confidence"`
	QualityScore float64   `json:"quality_score"`
	CurrentPrice float64   `json:"current_price"`
	Duration     int       `json:"duration"`
	DataPoints   int       `json:"data_points"`
	Reason       string    `json:"reason"`
	WinRate      float64   `json:"win_rate,omitempty"`
	TotalTrades  int       `json:"total_trades,omitempty"`
	Timestamp    time.Time `json:"timestamp"`
}

// 🔧 PERFORMANCE: Fast batch analysis with smart caching
// This solves the "25 forex pairs taking too long" problem
func (h *Handler) GetBestMarkets(c *fiber.Ctx) error {
	durationStr := c.Query("duration", "60")
	limitStr := c.Query("limit", "5")
	mode := c.Query("mode", "synthetics")

	duration, err := strconv.Atoi(durationStr)
	if err != nil || duration < 30 || duration > 3600 {
		duration = 60
	}

	limit, err := strconv.Atoi(limitStr)
	if err != nil || limit < 1 || limit > 20 {
		limit = 5
	}

	// Get all active markets
	allMarkets := h.storage.GetActiveMarkets()

	// Filter by mode
	var filteredMarkets []string
	for _, market := range allMarkets {
		marketType := getMarketType(market)

		switch mode {
		case "synthetics":
			if marketType == "volatility" || marketType == "crash_boom" {
				filteredMarkets = append(filteredMarkets, market)
			}
		case "forex":
			if marketType == "forex" {
				filteredMarkets = append(filteredMarkets, market)
			}
		case "both":
			filteredMarkets = append(filteredMarkets, market)
		}
	}

	if len(filteredMarkets) == 0 {
		return c.JSON(fiber.Map{
			"opportunities": []MarketOpportunity{},
			"message":       "No markets available for selected mode",
			"mode":          mode,
		})
	}

	// 🔧 PERFORMANCE: Smart processing order - synthetics first (faster)
	forexMarkets := []string{}
	synthMarkets := []string{}

	for _, market := range filteredMarkets {
		if getMarketType(market) == "forex" {
			forexMarkets = append(forexMarkets, market)
		} else {
			synthMarkets = append(synthMarkets, market)
		}
	}

	// Process synthetics first (they get data faster), then forex
	filteredMarkets = append(synthMarkets, forexMarkets...)

	// 🔧 PERFORMANCE: Use caching + smart limits
	opportunities := []MarketOpportunity{}
	processed := 0
	cacheHits := 0

	for _, market := range filteredMarkets {
		var prediction types.Prediction

		// Try cache first for faster response
		if cached := h.getCachedAnalysis(market, duration); cached != nil {
			prediction = types.Prediction{
				Market:       cached.Market,
				Direction:    cached.Direction,
				Confidence:   cached.Confidence,
				CurrentPrice: cached.CurrentPrice,
				Duration:     cached.Duration,
				DataPoints:   cached.DataPoints,
				Reason:       cached.Reason,
				Timestamp:    cached.Timestamp,
			}
			cacheHits++
		} else {
			// Only make API call if not cached
			prediction, err = h.engine.Predict(market, duration)
			if err != nil {
				continue
			}
		}

		// Skip if no clear direction or confidence below 58%
		if prediction.Direction == "NONE" || prediction.Confidence < 0.58 {
			continue
		}

		// Get historical stats (cached operation)
		stats := h.storage.GetStats(market)

		// Calculate quality score
		qualityScore := calculateQualityScore(prediction, stats)

		opportunity := MarketOpportunity{
			Market:       prediction.Market,
			MarketType:   getMarketType(prediction.Market),
			Direction:    prediction.Direction,
			Confidence:   prediction.Confidence,
			QualityScore: qualityScore,
			CurrentPrice: prediction.CurrentPrice,
			Duration:     prediction.Duration,
			DataPoints:   prediction.DataPoints,
			Reason:       prediction.Reason,
			Timestamp:    prediction.Timestamp,
		}

		// Add stats if available
		if stats != nil && stats.TotalTrades > 0 {
			opportunity.WinRate = stats.WinRate
			opportunity.TotalTrades = stats.TotalTrades
		}

		// Cache this analysis for future requests
		h.storeAnalysis(market, duration, opportunity)

		opportunities = append(opportunities, opportunity)
		processed++

		// 🔧 PERFORMANCE: Early exit when we have enough good opportunities
		if processed >= limit*3 && len(opportunities) >= limit {
			break
		}
	}

	// Sort by quality score (highest first)
	sort.Slice(opportunities, func(i, j int) bool {
		return opportunities[i].QualityScore > opportunities[j].QualityScore
	})

	// Limit results
	if len(opportunities) > limit {
		opportunities = opportunities[:limit]
	}

	return c.JSON(fiber.Map{
		"opportunities":  opportunities,
		"total_analyzed": len(filteredMarkets),
		"total_found":    len(opportunities),
		"mode":           mode,
		"duration":       duration,
		"timestamp":      time.Now(),
		"cache_used":     fmt.Sprintf("%.1f%%", cacheUsagePct(cacheHits, processed)),
	})
}

// cacheUsagePct avoids "NaN%" when no market produced a prediction.
func cacheUsagePct(hits, processed int) float64 {
	if processed <= 0 {
		return 0
	}
	return float64(hits) / float64(processed) * 100
}

// calculateQualityScore computes a 0-100 quality score for a prediction
// 🔧 FIXED: Adjusted for new 58% confidence threshold
func calculateQualityScore(pred types.Prediction, stats *types.Stats) float64 {
	score := 0.0

	// 1. Confidence weight (40 points max)
	// ✅ FIXED: Normalized for 58% minimum (was 65%)
	// At 58% confidence = 0 bonus points, at 82% = full 40 points
	normalizedConf := (pred.Confidence - 0.58) / (0.82 - 0.58)
	if normalizedConf < 0 {
		normalizedConf = 0
	}
	confidenceScore := normalizedConf * 40.0

	// 2. Historical win rate (30 points max)
	winRateScore := 0.0
	if stats != nil && stats.TotalTrades >= 5 {
		// Scale: 50% = 0 points, 70% = 30 points
		winRateScore = ((stats.WinRate - 50.0) / 20.0) * 30.0
		if winRateScore < 0 {
			winRateScore = 0
		}
		if winRateScore > 30 {
			winRateScore = 30
		}
	} else {
		// No history = neutral score (15 points)
		winRateScore = 15.0
	}

	// 3. Data quality (20 points max)
	// ✅ FIXED: Adjusted thresholds for new minimum requirements
	dataQualityScore := 0.0
	marketType := getMarketType(pred.Market)

	if marketType == "forex" {
		// Forex: 60 min, 80 good, 120+ excellent
		if pred.DataPoints >= 120 {
			dataQualityScore = 20.0
		} else if pred.DataPoints >= 80 {
			dataQualityScore = 15.0
		} else if pred.DataPoints >= 60 {
			dataQualityScore = 10.0
		} else {
			dataQualityScore = 5.0
		}
	} else {
		// Synthetics: 40 min, 60 good, 100+ excellent
		if pred.DataPoints >= 100 {
			dataQualityScore = 20.0
		} else if pred.DataPoints >= 60 {
			dataQualityScore = 15.0
		} else if pred.DataPoints >= 40 {
			dataQualityScore = 10.0
		} else {
			dataQualityScore = 5.0
		}
	}

	// 4. Recent performance (10 points max)
	streakScore := 0.0
	if stats != nil {
		if stats.CurrentStreak > 0 {
			streakScore = 10.0 // On a winning streak
		} else if stats.CurrentStreak < -2 {
			streakScore = 0.0 // On a losing streak
		} else {
			streakScore = 5.0 // Neutral
		}
	} else {
		streakScore = 5.0
	}

	score = confidenceScore + winRateScore + dataQualityScore + streakScore

	// Clamp to 0-100
	if score > 100 {
		score = 100
	}
	if score < 0 {
		score = 0
	}

	return score
}

// getMarketType determines market category
func getMarketType(market string) string {
	m := market
	if len(m) > 3 {
		m = m[:3]
	}

	switch m {
	case "frx", "AUD", "EUR", "GBP", "USD", "JPY", "CHF", "CAD", "NZD":
		return "forex"
	case "cra", "boo":
		return "crash_boom"
	default:
		return "volatility"
	}
}

// GetPrediction handles GET /predict/:market/:duration
func (h *Handler) GetPrediction(c *fiber.Ctx) error {
	market := strings.Clone(c.Params("market"))
	durationStr := c.Params("duration")

	duration, err := strconv.Atoi(durationStr)
	if err != nil || duration < 30 || duration > 3600 {
		return c.Status(400).JSON(fiber.Map{
			"error": "Invalid duration (must be between 30-3600 seconds)",
		})
	}

	prediction, err := h.engine.Predict(market, duration)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{
			"error": err.Error(),
		})
	}

	return c.JSON(prediction)
}

// GetAllPredictions handles GET /predict/all/:duration
func (h *Handler) GetAllPredictions(c *fiber.Ctx) error {
	durationStr := c.Params("duration")

	duration, err := strconv.Atoi(durationStr)
	if err != nil || duration < 30 || duration > 3600 {
		return c.Status(400).JSON(fiber.Map{
			"error": "Invalid duration (must be between 30-3600 seconds)",
		})
	}

	predictions := h.engine.PredictAll(duration)
	return c.JSON(predictions)
}

// GetStats handles GET /stats/:market
func (h *Handler) GetStats(c *fiber.Ctx) error {
	market := strings.Clone(c.Params("market"))
	stats := h.engine.GetStats(market)
	return c.JSON(stats)
}

// GetAllStats handles GET /stats
func (h *Handler) GetAllStats(c *fiber.Ctx) error {
	stats := h.engine.GetAllStats()
	return c.JSON(stats)
}

// GetMarkets handles GET /markets
func (h *Handler) GetMarkets(c *fiber.Ctx) error {
	markets := h.storage.GetActiveMarkets()
	response := make([]fiber.Map, len(markets))
	// Compare like with like: local now corrected by the feed clock skew.
	nowEpoch := h.storage.FeedNow()

	for i, market := range markets {
		tickCount := h.storage.GetTickCount(market)
		latestPrice := h.storage.GetLatestPrice(market)
		lastEpoch := h.storage.GetLatestEpoch(market)
		age := int64(0)
		if lastEpoch > 0 {
			age = nowEpoch - lastEpoch
			if age < 0 {
				age = 0
			}
		}

		response[i] = fiber.Map{
			"market":           market,
			"tick_count":       tickCount,
			"latest_price":     latestPrice,
			"last_tick_unix":   lastEpoch,
			"tick_age_seconds": age,
			"stale":            lastEpoch == 0 || age > staleTickSeconds,
			"active":           tickCount > 0,
		}
	}

	return c.JSON(response)
}

// Health handles GET /health
func (h *Handler) Health(c *fiber.Ctx) error {
	markets := h.storage.GetActiveMarkets()

	// Compare like with like: local now corrected by the feed clock skew.
	nowEpoch := h.storage.FeedNow()
	maxLag := int64(0)
	stale := 0
	for _, market := range markets {
		lastEpoch := h.storage.GetLatestEpoch(market)
		if lastEpoch == 0 {
			stale++
			continue
		}
		lag := nowEpoch - lastEpoch
		if lag < 0 {
			lag = 0
		}
		if lag > maxLag {
			maxLag = lag
		}
		if lag > staleTickSeconds {
			stale++
		}
	}

	resp := fiber.Map{
		"status":            "ok",
		"timestamp":         time.Now().UTC(),
		"active_markets":    len(markets),
		"stale_markets":     stale,
		"feed_lag_seconds":  maxLag,
		"feed_skew_seconds": h.storage.GetFeedSkew(),
		"markets":           markets,
	}
	if h.db != nil {
		queued, written, dropped, queueLen := h.db.Counters()
		resp["persistence"] = fiber.Map{
			"enabled":      true,
			"queued":       queued,
			"written":      written,
			"dropped":      dropped,
			"queue_length": queueLen,
		}
	}
	return c.JSON(resp)
}

// Live handles GET /live (liveness probe: the process is up)
func (h *Handler) Live(c *fiber.Ctx) error {
	return c.JSON(fiber.Map{"status": "alive", "timestamp": time.Now().UTC()})
}

// Ready handles GET /ready (readiness: collector connected with fresh ticks)
func (h *Handler) Ready(c *fiber.Ctx) error {
	markets := h.storage.GetActiveMarkets()
	nowEpoch := h.storage.FeedNow()

	fresh := 0
	for _, market := range markets {
		lastEpoch := h.storage.GetLatestEpoch(market)
		if lastEpoch > 0 && nowEpoch-lastEpoch <= staleTickSeconds {
			fresh++
		}
	}

	if fresh == 0 {
		return c.Status(503).JSON(fiber.Map{
			"status":         "not_ready",
			"active_markets": len(markets),
			"fresh_markets":  fresh,
		})
	}
	return c.JSON(fiber.Map{
		"status":         "ready",
		"active_markets": len(markets),
		"fresh_markets":  fresh,
	})
}

// Metrics handles GET /metrics (operational metrics for monitoring)
func (h *Handler) Metrics(c *fiber.Ctx) error {
	markets := h.storage.GetActiveMarkets()
	nowEpoch := h.storage.FeedNow()

	perMarket := make([]fiber.Map, 0, len(markets))
	totalTicks := 0
	for _, market := range markets {
		tickCount := h.storage.GetTickCount(market)
		lastEpoch := h.storage.GetLatestEpoch(market)
		age := int64(-1)
		if lastEpoch > 0 {
			age = nowEpoch - lastEpoch
			if age < 0 {
				age = 0
			}
		}
		totalTicks += tickCount
		perMarket = append(perMarket, fiber.Map{
			"market":           market,
			"ticks":            tickCount,
			"last_tick_unix":   lastEpoch,
			"tick_age_seconds": age,
			"stale":            age > staleTickSeconds,
		})
	}

	metrics := fiber.Map{
		"timestamp":         time.Now().UTC(),
		"active_markets":    len(markets),
		"total_ticks_mem":   totalTicks,
		"feed_skew_seconds": h.storage.GetFeedSkew(),
		"markets":           perMarket,
	}
	if h.db != nil {
		queued, written, dropped, queueLen := h.db.Counters()
		metrics["persistence"] = fiber.Map{
			"enabled":      true,
			"queued":       queued,
			"written":      written,
			"dropped":      dropped,
			"queue_length": queueLen,
		}
	}
	return c.JSON(metrics)
}

// WebSocketHandler handles WebSocket connections for real-time predictions
// ✅ OPTIMIZED: Updates every 10 seconds (6 requests/minute - within new limit)
func (h *Handler) WebSocketHandler(c *websocket.Conn) {
	market := strings.Clone(c.Params("market"))
	durationStr := c.Query("duration", "60")

	duration, err := strconv.Atoi(durationStr)
	if err != nil || duration < 30 || duration > 3600 {
		duration = 60
	}

	log.Printf("📡 WebSocket connected: %s (duration: %ds, optimized mode)", market, duration)

	defer func() {
		c.Close()
		log.Printf("📡 WebSocket disconnected: %s", market)
	}()

	// Hardening: refresh the read deadline on every pong so dead connections
	// are detected and closed instead of accumulating.
	c.SetPongHandler(func(appData string) error {
		_ = c.SetReadDeadline(time.Now().Add(90 * time.Second))
		return nil
	})
	_ = c.SetReadDeadline(time.Now().Add(90 * time.Second))

	// Send predictions every 10 seconds (6/min - within the rate limit)
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	// Send initial prediction immediately
	prediction, err := h.engine.Predict(market, duration)
	if err == nil {
		if err := c.WriteJSON(prediction); err != nil {
			log.Printf("⚠️ WebSocket write error: %v", err)
			return
		}
	}

	// Then send updates every 10 seconds
	for range ticker.C {
		prediction, err := h.engine.Predict(market, duration)
		if err != nil {
			log.Printf("⚠️ Prediction error: %v", err)
			continue
		}

		if err := c.WriteJSON(prediction); err != nil {
			log.Printf("⚠️ WebSocket write error: %v", err)
			return
		}

		// ✅ Log high-quality signals (adjusted threshold: 65% → 58%)
		if prediction.Direction != "NONE" && prediction.Confidence >= 0.65 {
			log.Printf("🎯 HIGH QUALITY SIGNAL: %s %s @ %.1f%% confidence",
				market, prediction.Direction, prediction.Confidence*100)
		}
	}
}

// GetResults handles GET /results/:market
func (h *Handler) GetResults(c *fiber.Ctx) error {
	market := strings.Clone(c.Params("market"))
	results := h.storage.GetResults(market)
	return c.JSON(results)
}

// GetIndicatorHistory handles GET /indicators/:market/:duration?limit=100
func (h *Handler) GetIndicatorHistory(c *fiber.Ctx) error {
	market := strings.Clone(c.Params("market"))
	duration, err := strconv.Atoi(c.Params("duration"))
	if err != nil || duration < 30 || duration > 3600 {
		return c.Status(400).JSON(fiber.Map{
			"error": "Invalid duration (must be between 30-3600 seconds)",
		})
	}
	limit, err := strconv.Atoi(c.Query("limit", "100"))
	if err != nil || limit < 1 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	return c.JSON(h.engine.GetIndicatorHistory(market, duration, limit))
}

// RunBacktest handles GET /backtest/:market/:duration?limit=100&walkforward=5
func (h *Handler) RunBacktest(c *fiber.Ctx) error {
	market := strings.Clone(c.Params("market"))
	duration, err := strconv.Atoi(c.Params("duration"))
	if err != nil || duration < 30 || duration > 3600 {
		return c.Status(400).JSON(fiber.Map{
			"error": "Invalid duration (must be between 30-3600 seconds)",
		})
	}
	limit, err := strconv.Atoi(c.Query("limit", "100"))
	if err != nil || limit < 1 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	folds, err := strconv.Atoi(c.Query("walkforward", "0"))
	if err != nil || folds < 0 {
		folds = 0
	}
	if folds > 20 {
		folds = 20
	}

	// Backtests are CPU-heavy: cache the result for 30 seconds per key.
	cacheKey := fmt.Sprintf("%s|%d|%d|%d", market, duration, limit, folds)
	h.backtestCacheMu.Lock()
	if cached, ok := h.backtestCache[cacheKey]; ok && time.Since(cached.Timestamp) < 30*time.Second {
		h.backtestCacheMu.Unlock()
		return c.JSON(cached.Result)
	}
	h.backtestCacheMu.Unlock()

	var result predictor.BacktestResult
	if folds > 0 {
		result = h.engine.BacktestWalkforward(market, duration, limit, folds)
	} else {
		result = h.engine.Backtest(market, duration, limit)
	}

	h.backtestCacheMu.Lock()
	h.backtestCache[cacheKey] = &CachedBacktest{Result: result, Timestamp: time.Now()}
	// Keep the cache small.
	if len(h.backtestCache) > 64 {
		for key := range h.backtestCache {
			delete(h.backtestCache, key)
			break
		}
	}
	h.backtestCacheMu.Unlock()

	return c.JSON(result)
}

// GetDrift handles GET /drift/:market/:duration — full-history directional
// drift analysis using the persisted continuous candle backbone. Read-only.
func (h *Handler) GetDrift(c *fiber.Ctx) error {
	market := strings.Clone(c.Params("market"))
	duration, err := strconv.Atoi(c.Params("duration"))
	if err != nil || duration < 30 || duration > 3600 {
		return c.Status(400).JSON(fiber.Map{
			"error": "Invalid duration (must be between 30-3600 seconds)",
		})
	}
	result, err := predictor.AnalyzeDrift(h.db, market, duration)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": err.Error()})
	}
	return c.JSON(result)
}

// GetOptimizeDuration handles GET /optimize/:market?durations=30,60,120,180,300
// — compares durations for a market and reports the best one.
func (h *Handler) GetOptimizeDuration(c *fiber.Ctx) error {
	market := strings.Clone(c.Params("market"))
	durations := []int{30, 60, 120, 180, 300}
	if q := c.Query("durations", ""); q != "" {
		parsed := []int{}
		for _, part := range strings.Split(q, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(part))
			if err == nil && n >= 30 && n <= 3600 {
				parsed = append(parsed, n)
			}
		}
		if len(parsed) > 0 {
			durations = parsed
		}
	}
	return c.JSON(h.engine.OptimizeDuration(market, durations))
}

// GetDecision handles GET /decision/:market/:duration — final trade
// recommendation (UP/DOWN/NO_TRADE) with probability. Decision-support only.
func (h *Handler) GetDecision(c *fiber.Ctx) error {
	market := strings.Clone(c.Params("market"))
	duration, err := strconv.Atoi(c.Params("duration"))
	if err != nil || duration < 30 || duration > 3600 {
		return c.Status(400).JSON(fiber.Map{
			"error": "Invalid duration (must be between 30-3600 seconds)",
		})
	}
	return c.JSON(predictor.Decide(h.db, market, duration))
}

// GetPerformanceSummary handles GET /performance
func (h *Handler) GetPerformanceSummary(c *fiber.Ctx) error {
	summary := h.tracker.GetPerformanceSummary()
	return c.SendString(summary)
}

package predictor

import (
	"strings"
	"time"

	"otc-predictor/internal/candles"
	"otc-predictor/internal/indicators"
	"otc-predictor/pkg/types"
)

// maxAnalysisCandles is the rolling window of candles used for indicator
// calculation. It is large enough for EMA50, RSI divergence (40-bar looks),
// chart patterns (50) and support/resistance (80) without O(n^2) blowups.
const maxAnalysisCandles = 300

// IndicatorPoint is one candle close with its technical indicator snapshot.
type IndicatorPoint struct {
	Time       time.Time        `json:"time"`
	Open       float64          `json:"open"`
	High       float64          `json:"high"`
	Low        float64          `json:"low"`
	Close      float64          `json:"close"`
	Volume     float64          `json:"volume"`
	Indicators types.Indicators `json:"indicators"`
}

// IndicatorHistory is the response of GET /api/indicators/:market/:duration.
type IndicatorHistory struct {
	Market              string           `json:"market"`
	MarketType          string           `json:"market_type"`
	Duration            int              `json:"duration"`
	CandlePeriodSeconds float64          `json:"candle_period_seconds"`
	Candles             int              `json:"candles"`
	Returned            int              `json:"returned"`
	Points              []IndicatorPoint `json:"points"`
}

// GetIndicatorHistory returns the most recent `limit` candles of a market with
// the indicator values computed at each candle close using only past candles.
func (e *Engine) GetIndicatorHistory(market string, duration, limit int) IndicatorHistory {
	market = strings.Clone(market)
	marketType := getMarketTypeHelper(market)
	tfConfig := candles.GetTimeframeConfig(duration, marketType)

	history := IndicatorHistory{
		Market:              market,
		MarketType:          marketType,
		Duration:            duration,
		CandlePeriodSeconds: tfConfig.CandlePeriod.Seconds(),
		Points:              []IndicatorPoint{},
	}

	ticks := e.storage.GetAllTicks(market)
	if len(ticks) == 0 {
		return history
	}

	candleData := candles.TicksToCandles(ticks, tfConfig.CandlePeriod)
	history.Candles = len(candleData)
	if len(candleData) == 0 {
		return history
	}

	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}

	closes := candles.CandlesToTicks(candleData)
	start := len(candleData) - limit
	if start < 0 {
		start = 0
	}

	points := make([]IndicatorPoint, 0, len(candleData)-start)
	for idx := start; idx < len(candleData); idx++ {
		winStart := idx + 1 - maxAnalysisCandles
		if winStart < 0 {
			winStart = 0
		}
		inds := indicators.CalculateAllIndicators(closes[winStart:idx+1], e.config.Strategy)
		c := candleData[idx]
		points = append(points, IndicatorPoint{
			Time:       c.Timestamp,
			Open:       c.Open,
			High:       c.High,
			Low:        c.Low,
			Close:      c.Close,
			Volume:     c.Volume,
			Indicators: inds,
		})
	}

	history.Points = points
	history.Returned = len(points)
	return history
}

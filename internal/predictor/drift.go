package predictor

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"otc-predictor/internal/persistence"
)

// DriftDayStat is the drift breakdown for one UTC day.
type DriftDayStat struct {
	Day      string  `json:"day"`
	Candles  int     `json:"candles"`
	UpWins   int     `json:"up_wins"`
	DownWins int     `json:"down_wins"`
	Ties     int     `json:"ties"`
	UpRate   float64 `json:"up_rate"`
	DownRate float64 `json:"down_rate"`
}

// DriftResult is the response of the full-history drift analysis.
//
// It answers a single question using the CONTINUOUS candle backbone stored in
// SQLite (30s candles for synthetics, which have ~100% coverage over the whole
// retention window): "over the next `duration` seconds, is the price more often
// higher (UP) or lower (DOWN) than now?"
//
// This is a GROSS drift measured on candle closes (no spread/payout deduction).
// It is the right tool to confirm that a structural directional bias exists and
// is stable across days; the net-of-cost edge is measured by the tick backtest.
type DriftResult struct {
	Market            string         `json:"market"`
	MarketType        string         `json:"market_type"`
	Duration          int            `json:"duration"`
	AnalysisPeriodSec int            `json:"analysis_period_seconds"`
	LookaheadCandles  int            `json:"lookahead_candles"`
	TotalCandles      int            `json:"total_candles"`
	EvaluatedPoints   int            `json:"evaluated_points"`
	UpWins            int            `json:"up_wins"`
	DownWins          int            `json:"down_wins"`
	Ties              int            `json:"ties"`
	UpRate            float64        `json:"up_rate"`
	DownRate          float64        `json:"down_rate"`
	DriftDirection    string         `json:"drift_direction"`
	DriftStrength     float64        `json:"drift_strength"`
	FirstCandle       time.Time      `json:"first_candle"`
	LastCandle        time.Time      `json:"last_candle"`
	ByDay             []DriftDayStat `json:"by_day"`
	Note              string         `json:"note,omitempty"`
	GeneratedAt       time.Time      `json:"generated_at"`
}

// driftAnalysisPeriod returns the continuous candle period used to measure
// drift. Synthetics use the 30s backbone (100% coverage); forex uses 1m.
func driftAnalysisPeriod(marketType string) int {
	if marketType == "forex" {
		return 60
	}
	return 30
}

// AnalyzeDrift computes the full-history directional drift for a market over a
// given duration, using persisted candles from SQLite.
func AnalyzeDrift(db *persistence.DB, market string, duration int) (DriftResult, error) {
	market = strings.Clone(market)
	marketType := getMarketTypeHelper(market)
	periodSec := driftAnalysisPeriod(marketType)
	lookahead := duration / periodSec
	if lookahead < 1 {
		lookahead = 1
	}

	res := DriftResult{
		Market:            market,
		MarketType:        marketType,
		Duration:          duration,
		AnalysisPeriodSec: periodSec,
		LookaheadCandles:  lookahead,
		DriftDirection:    "NONE",
		ByDay:             []DriftDayStat{},
		GeneratedAt:       time.Now().UTC(),
	}

	if db == nil {
		res.Note = "persistencia desactivada"
		return res, nil
	}

	candleData, err := db.LoadCandles(market, periodSec, 0)
	if err != nil {
		return res, fmt.Errorf("load candles: %w", err)
	}
	res.TotalCandles = len(candleData)
	if len(candleData) == 0 {
		res.Note = "sin velas persistidas para este mercado/periodo"
		return res, nil
	}
	res.FirstCandle = candleData[0].Timestamp
	res.LastCandle = candleData[len(candleData)-1].Timestamp

	if len(candleData) <= lookahead {
		res.Note = fmt.Sprintf("histórico insuficiente: %d velas <= lookahead %d", len(candleData), lookahead)
		return res, nil
	}

	// day -> stats
	dayOrder := []string{}
	dayMap := map[string]*DriftDayStat{}
	getDay := func(day string) *DriftDayStat {
		if d, ok := dayMap[day]; ok {
			return d
		}
		d := &DriftDayStat{Day: day}
		dayMap[day] = d
		dayOrder = append(dayOrder, day)
		return d
	}

	for i := 0; i+lookahead < len(candleData); i++ {
		entry := candleData[i].Close
		exit := candleData[i+lookahead].Close

		day := candleData[i].Timestamp.UTC().Format("2006-01-02")
		ds := getDay(day)
		ds.Candles++
		res.EvaluatedPoints++

		switch {
		case exit > entry:
			res.UpWins++
			ds.UpWins++
		case exit < entry:
			res.DownWins++
			ds.DownWins++
		default:
			res.Ties++
			ds.Ties++
		}
	}

	if res.EvaluatedPoints > 0 {
		res.UpRate = 100.0 * float64(res.UpWins) / float64(res.EvaluatedPoints)
		res.DownRate = 100.0 * float64(res.DownWins) / float64(res.EvaluatedPoints)
	}

	if res.UpRate > res.DownRate {
		res.DriftDirection = "UP"
		res.DriftStrength = res.UpRate - res.DownRate
	} else if res.DownRate > res.UpRate {
		res.DriftDirection = "DOWN"
		res.DriftStrength = res.DownRate - res.UpRate
	}

	sort.Strings(dayOrder)
	for _, day := range dayOrder {
		ds := dayMap[day]
		if ds.Candles > 0 {
			ds.UpRate = 100.0 * float64(ds.UpWins) / float64(ds.Candles)
			ds.DownRate = 100.0 * float64(ds.DownWins) / float64(ds.Candles)
		}
		res.ByDay = append(res.ByDay, *ds)
	}

	if res.EvaluatedPoints < 100 {
		res.Note = fmt.Sprintf("muestra pequeña: %d puntos evaluados", res.EvaluatedPoints)
	}

	return res, nil
}

package predictor

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"otc-predictor/internal/candles"
	"otc-predictor/internal/payout"
)

const (
	backtestWindowCandles  = 300
	backtestMaxEvalCandles = 1200
	backtestWarmupCandles  = 60
	// minStatisticalTrades is the sample size below which win rates are not
	// statistically meaningful; the result is flagged accordingly.
	minStatisticalTrades = 30
)

// BacktestTrade is one simulated trade produced by the historical backtest.
type BacktestTrade struct {
	SignalTime   time.Time `json:"signal_time"`
	EntryTime    time.Time `json:"entry_time"`
	ExitTime     time.Time `json:"exit_time"`
	Direction    string    `json:"direction"`
	Confidence   float64   `json:"confidence"`
	Reason       string    `json:"reason"`
	EntryPrice   float64   `json:"entry_price"`
	ExitPrice    float64   `json:"exit_price"`
	EntryBid     float64   `json:"entry_bid,omitempty"`
	EntryAsk     float64   `json:"entry_ask,omitempty"`
	ExitBid      float64   `json:"exit_bid,omitempty"`
	ExitAsk      float64   `json:"exit_ask,omitempty"`
	SpreadCost   bool      `json:"spread_cost_applied"`
	PriceMovePct float64   `json:"price_move_pct"`
	Won          bool      `json:"won"`
	ProfitLoss   float64   `json:"profit_loss"`
}

// ConfidenceBucket shows how a confidence range actually performed.
type ConfidenceBucket struct {
	Range   string  `json:"range"`
	Trades  int     `json:"trades"`
	Wins    int     `json:"wins"`
	WinRate float64 `json:"win_rate"`
}

// WalkforwardFold is the performance of one contiguous slice of the evaluated
// history, used to check strategy stability over time.
type WalkforwardFold struct {
	Fold       int     `json:"fold"`
	Candles    int     `json:"candles"`
	Trades     int     `json:"trades"`
	Wins       int     `json:"wins"`
	WinRate    float64 `json:"win_rate"`
	ProfitLoss float64 `json:"profit_loss"`
}

// BacktestResult is the response of GET /api/backtest/:market/:duration.
type BacktestResult struct {
	Market              string  `json:"market"`
	MarketType          string  `json:"market_type"`
	Duration            int     `json:"duration"`
	CandlePeriodSeconds float64 `json:"candle_period_seconds"`
	TicksUsed           int     `json:"ticks_used"`
	Candles             int     `json:"candles"`
	EvaluatedPoints     int     `json:"evaluated_points"`
	SkippedOverlap      int     `json:"skipped_overlap"`
	SkippedUnfinished   int     `json:"skipped_unfinished"`
	TotalTrades         int     `json:"total_trades"`
	Wins                int     `json:"wins"`
	Losses              int     `json:"losses"`
	WinRate             float64 `json:"win_rate"`
	WinRateCILow        float64 `json:"win_rate_ci_low"`  // Wilson 95% lower bound (%)
	WinRateCIHigh       float64 `json:"win_rate_ci_high"` // Wilson 95% upper bound (%)
	BreakEvenWinRate    float64 `json:"break_even_win_rate"`
	TotalProfitLoss     float64 `json:"total_profit_loss"`
	ReturnOnStakePct    float64 `json:"return_on_stake_pct"`
	MaxDrawdown         float64 `json:"max_drawdown"`
	ProfitFactor        float64 `json:"profit_factor"`
	AvgConfidence       float64 `json:"avg_confidence"`
	Stake               float64 `json:"stake"`
	PayoutRate          float64 `json:"payout_rate"`
	PayoutSource        string  `json:"payout_source"` // deriv_proposal | config_fallback
	SpreadCostTrades    int     `json:"spread_cost_trades"`
	SpreadDataAvailable bool    `json:"spread_data_available"`
	SpreadModel         string  `json:"spread_model"`

	// Baseline comparison: what always-UP / always-DOWN would have earned on
	// the same candles with the same execution rules (per candle, no overlap
	// rule). If the strategy cannot beat these, it adds no value.
	BaselinePoints         int     `json:"baseline_points"`
	BaselineAlwaysUpWins   int     `json:"baseline_always_up_wins"`
	BaselineAlwaysUpRate   float64 `json:"baseline_always_up_win_rate"`
	BaselineAlwaysDownWins int     `json:"baseline_always_down_wins"`
	BaselineAlwaysDownRate float64 `json:"baseline_always_down_win_rate"`

	Walkforward []WalkforwardFold `json:"walkforward,omitempty"`

	ConfidenceBuckets []ConfidenceBucket `json:"confidence_buckets"`
	Trades            []BacktestTrade    `json:"trades"`
	Note              string             `json:"note,omitempty"`
	GeneratedAt       time.Time          `json:"generated_at"`
}

// Backtest replays the strategy over the stored tick history of a market.
func (e *Engine) Backtest(market string, duration, maxReturn int) BacktestResult {
	return e.runBacktest(market, duration, maxReturn, 0)
}

// BacktestWalkforward is Backtest plus a walk-forward breakdown in `folds`
// contiguous slices of the evaluated history.
func (e *Engine) BacktestWalkforward(market string, duration, maxReturn, folds int) BacktestResult {
	return e.runBacktest(market, duration, maxReturn, folds)
}

// runBacktest implements the replay. `folds` > 0 enables the walk-forward
// breakdown.
//
// Rules (no look-ahead):
//   - The signal is generated at each candle close using only the closes up to
//     that candle (rolling window of 300 candles).
//   - Entry happens on the first tick at/after the candle close.
//   - Only one open trade per market at a time (overlapping signals are skipped).
//   - Exit happens on the first tick at/after entry + duration.
//   - Conservative execution with real bid/ask from the ticks:
//     UP: buy at ask, exit at bid; DOWN: buy at bid, exit at ask.
//     With no bid/ask available it falls back to mid prices.
//   - P/L: win = +stake*payout_rate, loss = -stake.
func (e *Engine) runBacktest(market string, duration, maxReturn, folds int) BacktestResult {
	market = strings.Clone(market)
	marketType := getMarketTypeHelper(market)
	tfConfig := candles.GetTimeframeConfig(duration, marketType)

	// Payout: real from Deriv when available, configured fallback otherwise.
	payoutRate := e.config.Backtest.PayoutRate
	payoutSource := payout.SourceConfig
	if e.payoutProvider != nil {
		payoutRate, payoutSource = e.payoutProvider.RateFor(market, duration)
	}

	res := BacktestResult{
		Market:              market,
		MarketType:          marketType,
		Duration:            duration,
		CandlePeriodSeconds: tfConfig.CandlePeriod.Seconds(),
		Stake:               e.config.Backtest.Stake,
		PayoutRate:          payoutRate,
		PayoutSource:        payoutSource,
		SpreadModel:         "Conservador con bid/ask reales: UP compra al ask y cierra al bid; DOWN compra al bid y cierra al ask.",
		ConfidenceBuckets:   []ConfidenceBucket{},
		Trades:              []BacktestTrade{},
		GeneratedAt:         time.Now().UTC(),
	}
	if res.Stake <= 0 {
		res.Stake = 10
	}
	if res.PayoutRate <= 0 || res.PayoutRate >= 1 {
		res.PayoutRate = 0.85
	}
	res.BreakEvenWinRate = (1.0 / (1.0 + res.PayoutRate)) * 100.0
	if maxReturn <= 0 {
		maxReturn = 100
	}
	if maxReturn > 500 {
		maxReturn = 500
	}
	if folds < 0 {
		folds = 0
	}
	if folds > 20 {
		folds = 20
	}

	ticks := e.storage.GetAllTicks(market)
	res.TicksUsed = len(ticks)
	if len(ticks) == 0 {
		res.Note = "Sin datos de ticks para este mercado"
		return res
	}

	spreadTicks := 0
	for _, t := range ticks {
		if t.Bid > 0 && t.Ask > 0 {
			spreadTicks++
		}
	}
	res.SpreadDataAvailable = spreadTicks > 0

	candleData := candles.TicksToCandles(ticks, tfConfig.CandlePeriod)
	res.Candles = len(candleData)
	if len(candleData) <= backtestWarmupCandles {
		res.Note = fmt.Sprintf("Datos insuficientes: %d velas (se necesitan más de %d para calentar indicadores)", len(candleData), backtestWarmupCandles)
		return res
	}

	closes := candles.CandlesToTicks(candleData)

	// Evaluate only the most recent candles to keep the endpoint fast.
	evalStart := len(candleData) - backtestMaxEvalCandles
	if evalStart < backtestWarmupCandles {
		evalStart = backtestWarmupCandles
	}
	evalRange := len(candleData) - 1 - evalStart

	bucketDefs := []struct {
		label  string
		lo, hi float64
	}{
		{"<65%", 0.0, 0.65},
		{"65-70%", 0.65, 0.70},
		{"70-75%", 0.70, 0.75},
		{">=75%", 0.75, 1.01},
	}
	bucketTrades := make([]int, len(bucketDefs))
	bucketWins := make([]int, len(bucketDefs))

	foldTrades := make([]int, folds)
	foldWins := make([]int, folds)
	foldPL := make([]float64, folds)
	foldCandles := make([]int, folds)

	allTrades := make([]BacktestTrade, 0)
	var lastExit time.Time
	peakPL, cumPL, maxDD := 0.0, 0.0, 0.0
	grossWin, grossLoss := 0.0, 0.0
	sumConfidence := 0.0
	dur := time.Duration(duration) * time.Second
	lastTickTime := ticks[len(ticks)-1].Timestamp

	for ci := evalStart; ci < len(candleData)-1; ci++ {
		candle := candleData[ci]
		closeTime := candle.Timestamp.Add(tfConfig.CandlePeriod)

		// No tick after the candle close means the candle is not confirmed yet.
		if !lastTickTime.After(closeTime) {
			break
		}
		// We need ticks far enough in the future to close a trade.
		if lastTickTime.Before(closeTime.Add(dur)) {
			break
		}

		entryIdx := sort.Search(len(ticks), func(i int) bool {
			return !ticks[i].Timestamp.Before(closeTime)
		})
		if entryIdx >= len(ticks) {
			break
		}
		entryTick := ticks[entryIdx]

		expiryTarget := entryTick.Timestamp.Add(dur)
		exitIdx := sort.Search(len(ticks), func(i int) bool {
			return !ticks[i].Timestamp.Before(expiryTarget)
		})
		if exitIdx >= len(ticks) {
			// Trade window not finished yet.
			res.SkippedUnfinished++
			continue
		}
		exitTick := ticks[exitIdx]

		// ---- Baseline (always UP / always DOWN on the same candle, no overlap
		// rule): measures what a coin-flip strategy would have earned.
		if entryTick.Bid > 0 && entryTick.Ask > 0 && exitTick.Bid > 0 && exitTick.Ask > 0 {
			res.BaselinePoints++
			upWin := exitTick.Bid > entryTick.Ask
			downWin := exitTick.Ask < entryTick.Bid
			if upWin {
				res.BaselineAlwaysUpWins++
			}
			if downWin {
				res.BaselineAlwaysDownWins++
			}
		}

		// ---- Strategy evaluation (one open trade per market at a time)
		if !lastExit.IsZero() && !entryTick.Timestamp.After(lastExit) {
			res.SkippedOverlap++
			continue
		}

		winStart := ci + 1 - backtestWindowCandles
		if winStart < 0 {
			winStart = 0
		}
		pred := e.strategy.GeneratePrediction(market, closes[winStart:ci+1], duration)
		res.EvaluatedPoints++

		if folds > 0 && evalRange > 0 {
			fi := (ci - evalStart) * folds / evalRange
			if fi >= folds {
				fi = folds - 1
			}
			foldCandles[fi]++
		}

		if pred.Direction == "NONE" {
			continue
		}

		// Mirror Engine.Predict: quality boost when there is abundant candle data.
		if ci+1-winStart >= tfConfig.MinCandles*2 {
			pred.Confidence *= 1.05
			if pred.Confidence > 0.95 {
				pred.Confidence = 0.95
			}
		}

		useSpread := entryTick.Bid > 0 && entryTick.Ask > 0 && exitTick.Bid > 0 && exitTick.Ask > 0
		var entryPrice, exitPrice float64
		switch pred.Direction {
		case "UP":
			if useSpread {
				entryPrice = entryTick.Ask
				exitPrice = exitTick.Bid
			} else {
				entryPrice = entryTick.Price
				exitPrice = exitTick.Price
			}
		case "DOWN":
			if useSpread {
				entryPrice = entryTick.Bid
				exitPrice = exitTick.Ask
			} else {
				entryPrice = entryTick.Price
				exitPrice = exitTick.Price
			}
		default:
			continue
		}

		won := false
		if pred.Direction == "UP" && exitPrice > entryPrice {
			won = true
		} else if pred.Direction == "DOWN" && exitPrice < entryPrice {
			won = true
		}

		pl := -res.Stake
		if won {
			pl = res.Stake * res.PayoutRate
			grossWin += pl
			res.Wins++
		} else {
			grossLoss += -pl
			res.Losses++
		}
		if useSpread {
			res.SpreadCostTrades++
		}

		cumPL += pl
		if cumPL > peakPL {
			peakPL = cumPL
		}
		if dd := peakPL - cumPL; dd > maxDD {
			maxDD = dd
		}

		if folds > 0 && evalRange > 0 {
			fi := (ci - evalStart) * folds / evalRange
			if fi >= folds {
				fi = folds - 1
			}
			foldTrades[fi]++
			if won {
				foldWins[fi]++
			}
			foldPL[fi] += pl
		}

		sumConfidence += pred.Confidence
		for bi, b := range bucketDefs {
			if pred.Confidence >= b.lo && pred.Confidence < b.hi {
				bucketTrades[bi]++
				if won {
					bucketWins[bi]++
				}
				break
			}
		}

		priceMovePct := 0.0
		if entryTick.Price != 0 {
			priceMovePct = (exitTick.Price - entryTick.Price) / entryTick.Price * 100
		}

		allTrades = append(allTrades, BacktestTrade{
			SignalTime:   closeTime,
			EntryTime:    entryTick.Timestamp,
			ExitTime:     exitTick.Timestamp,
			Direction:    pred.Direction,
			Confidence:   pred.Confidence,
			Reason:       pred.Reason,
			EntryPrice:   entryPrice,
			ExitPrice:    exitPrice,
			EntryBid:     entryTick.Bid,
			EntryAsk:     entryTick.Ask,
			ExitBid:      exitTick.Bid,
			ExitAsk:      exitTick.Ask,
			SpreadCost:   useSpread,
			PriceMovePct: priceMovePct,
			Won:          won,
			ProfitLoss:   pl,
		})

		lastExit = exitTick.Timestamp
	}

	res.TotalTrades = res.Wins + res.Losses
	if res.TotalTrades > 0 {
		res.WinRate = float64(res.Wins) / float64(res.TotalTrades) * 100.0
		res.WinRateCILow, res.WinRateCIHigh = wilsonInterval(res.Wins, res.TotalTrades)
		res.AvgConfidence = sumConfidence / float64(res.TotalTrades)
		res.TotalProfitLoss = cumPL
		res.ReturnOnStakePct = cumPL / (float64(res.TotalTrades) * res.Stake) * 100.0
		res.MaxDrawdown = maxDD
		if grossLoss > 0 {
			res.ProfitFactor = grossWin / grossLoss
		}
	}
	if res.BaselinePoints > 0 {
		res.BaselineAlwaysUpRate = float64(res.BaselineAlwaysUpWins) / float64(res.BaselinePoints) * 100.0
		res.BaselineAlwaysDownRate = float64(res.BaselineAlwaysDownWins) / float64(res.BaselinePoints) * 100.0
	}

	for bi, b := range bucketDefs {
		wr := 0.0
		if bucketTrades[bi] > 0 {
			wr = float64(bucketWins[bi]) / float64(bucketTrades[bi]) * 100.0
		}
		res.ConfidenceBuckets = append(res.ConfidenceBuckets, ConfidenceBucket{
			Range:   b.label,
			Trades:  bucketTrades[bi],
			Wins:    bucketWins[bi],
			WinRate: wr,
		})
	}

	if folds > 0 {
		for fi := 0; fi < folds; fi++ {
			fold := WalkforwardFold{Fold: fi + 1, Candles: foldCandles[fi], Trades: foldTrades[fi], Wins: foldWins[fi], ProfitLoss: foldPL[fi]}
			if foldTrades[fi] > 0 {
				fold.WinRate = float64(foldWins[fi]) / float64(foldTrades[fi]) * 100.0
			}
			res.Walkforward = append(res.Walkforward, fold)
		}
	}

	if res.TotalTrades == 0 {
		if res.Note == "" {
			res.Note = "Sin señales ejecutables en el histórico disponible"
		}
	} else if res.TotalTrades < minStatisticalTrades {
		if res.Note == "" {
			res.Note = fmt.Sprintf("Muestra pequeña (%d trades < %d): el win rate no es estadísticamente concluyente", res.TotalTrades, minStatisticalTrades)
		} else {
			res.Note += fmt.Sprintf(" Muestra pequeña (%d trades < %d).", res.TotalTrades, minStatisticalTrades)
		}
	}

	if len(allTrades) > maxReturn {
		allTrades = allTrades[len(allTrades)-maxReturn:]
	}
	res.Trades = allTrades

	return res
}

// wilsonInterval returns the 95% Wilson confidence interval (in percent) for
// a binomial proportion. It is well behaved for small samples and p near 0/1.
func wilsonInterval(wins, trials int) (low, high float64) {
	if trials == 0 {
		return 0, 0
	}
	const z = 1.959963985 // 95% two-sided
	n := float64(trials)
	p := float64(wins) / n

	denominator := 1 + z*z/n
	center := p + z*z/(2*n)
	spread := z * math.Sqrt(p*(1-p)/n+z*z/(4*n*n))

	low = (center - spread) / denominator
	high = (center + spread) / denominator
	if low < 0 {
		low = 0
	}
	if high > 1 {
		high = 1
	}
	return low * 100, high * 100
}

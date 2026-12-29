package predictor

import (
	"strings"
	"time"
)

// DurationResult is the backtest outcome for one candidate duration.
type DurationResult struct {
	Duration         int     `json:"duration"`
	Trades           int     `json:"trades"`
	Wins             int     `json:"wins"`
	WinRate          float64 `json:"win_rate"`
	WinRateCILow     float64 `json:"win_rate_ci_low"`
	WinRateCIHigh    float64 `json:"win_rate_ci_high"`
	TotalProfitLoss  float64 `json:"total_profit_loss"`
	BreakEvenWinRate float64 `json:"break_even_win_rate"`
	PayoutRate       float64 `json:"payout_rate"`
	PayoutSource     string  `json:"payout_source"`
	AboveBreakEven   bool    `json:"above_break_even"`
	SufficientSample bool    `json:"sufficient_sample"`
}

// DurationOptimization compares several durations for one market.
type DurationOptimization struct {
	Market      string           `json:"market"`
	Results     []DurationResult `json:"results"`
	Best        *DurationResult  `json:"best"`
	GeneratedAt time.Time        `json:"generated_at"`
	Note        string           `json:"note,omitempty"`
}

const minSampleForBest = 30

// OptimizeDuration runs the (spread-adjusted) backtest for each candidate
// duration and reports which duration performs best. For crash/boom markets
// the strategy is the drift, so this finds the duration with the strongest
// drift win-rate. Durations with fewer than minSampleForBest trades are still
// reported but excluded from the "best" selection.
func (e *Engine) OptimizeDuration(market string, durations []int) DurationOptimization {
	market = strings.Clone(market)
	opt := DurationOptimization{Market: market, GeneratedAt: time.Now().UTC()}

	for _, d := range durations {
		bt := e.Backtest(market, d, 1) // aggregates only
		dr := DurationResult{
			Duration:         d,
			Trades:           bt.TotalTrades,
			Wins:             bt.Wins,
			WinRate:          bt.WinRate,
			WinRateCILow:     bt.WinRateCILow,
			WinRateCIHigh:    bt.WinRateCIHigh,
			TotalProfitLoss:  bt.TotalProfitLoss,
			BreakEvenWinRate: bt.BreakEvenWinRate,
			PayoutRate:       bt.PayoutRate,
			PayoutSource:     bt.PayoutSource,
			AboveBreakEven:   bt.WinRate > bt.BreakEvenWinRate,
			SufficientSample: bt.TotalTrades >= minSampleForBest,
		}
		opt.Results = append(opt.Results, dr)

		if dr.SufficientSample && (opt.Best == nil || dr.WinRate > opt.Best.WinRate) {
			c := dr
			opt.Best = &c
		}
	}

	if opt.Best == nil {
		opt.Note = "ninguna duración alcanzó muestra suficiente (>=30 trades)"
	}
	return opt
}

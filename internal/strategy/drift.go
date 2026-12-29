package strategy

import (
	"fmt"
	"strings"

	"otc-predictor/pkg/types"
)

// DriftStrategy rides the structural directional drift of Crash/Boom indices.
//
// Crash indices climb slowly and crash sharply, so over any short window the
// price ends higher most of the time (UP drift). Boom indices are the mirror
// image (DOWN drift). This was validated over 5 days of persisted candles and
// confirmed by the spread-adjusted tick backtest baseline:
//
//	crash_300/500/1000  -> UP  82-94%
//	boom_300/500/1000   -> DOWN 83-94%
//
// Break-even at payout 0.884 is ~53%, so the drift is far above it. This
// strategy intentionally bypasses the indicator/consensus machinery for
// crash/boom markets and always signals in the drift direction (Option A:
// replace the previous crash/boom analysis, which fought the drift and lost).
type DriftStrategy struct {
	// confidence reflects the validated drift win-rate band (82-94%).
	confidence float64
}

// NewDriftStrategy creates the drift strategy. The config is accepted for
// signature symmetry with the other strategies but the drift direction is a
// structural market property, not indicator-driven.
func NewDriftStrategy(_ types.StrategyConfig) *DriftStrategy {
	return &DriftStrategy{confidence: 0.90}
}

// Predict returns the drift-direction prediction for a Crash/Boom market.
// It fills in the base prediction (which already carries market, duration and
// timestamp) and returns it directly.
func (s *DriftStrategy) Predict(market string, base types.Prediction, duration int) types.Prediction {
	p := base
	p.Duration = duration

	direction, name := driftDirection(market)
	p.Direction = direction
	p.Confidence = s.confidence
	if direction == "NONE" {
		p.Reason = "[drift] mercado no reconocido como crash/boom"
		return p
	}

	p.Reason = fmt.Sprintf(
		"[drift] %s: deriva estructural %s validada 82-94%% en 5 días (ajustada a spread)",
		name, direction,
	)
	return p
}

// driftDirection maps a crash/boom market to its structural drift direction.
func driftDirection(market string) (direction, name string) {
	m := strings.ToLower(market)
	switch {
	case strings.Contains(m, "crash"):
		return "UP", "Crash"
	case strings.Contains(m, "boom"):
		return "DOWN", "Boom"
	default:
		return "NONE", "Desconocido"
	}
}

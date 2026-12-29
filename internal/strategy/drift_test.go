package strategy

import (
	"strings"
	"testing"
	"time"

	"otc-predictor/pkg/types"
)

func TestDriftDirection(t *testing.T) {
	cases := map[string]string{
		"crash_300_1s":  "UP",
		"crash_500_1s":  "UP",
		"crash_1000_1s": "UP",
		"boom_300_1s":   "DOWN",
		"boom_500_1s":   "DOWN",
		"boom_1000_1s":  "DOWN",
	}
	for market, want := range cases {
		got, _ := driftDirection(market)
		if got != want {
			t.Errorf("driftDirection(%s) = %s, want %s", market, got, want)
		}
	}
}

func TestDriftPredict(t *testing.T) {
	s := NewDriftStrategy(types.StrategyConfig{})

	p := s.Predict("crash_500_1s", types.Prediction{Market: "crash_500_1s"}, 60)
	if p.Direction != "UP" {
		t.Errorf("crash direction = %s, want UP", p.Direction)
	}
	if p.Confidence != 0.90 {
		t.Errorf("confidence = %v, want 0.90", p.Confidence)
	}
	if !strings.Contains(p.Reason, "drift") {
		t.Errorf("reason should mention drift: %s", p.Reason)
	}

	pb := s.Predict("boom_1000_1s", types.Prediction{Market: "boom_1000_1s"}, 60)
	if pb.Direction != "DOWN" {
		t.Errorf("boom direction = %s, want DOWN", pb.Direction)
	}
}

// TestCombinedRoutesCrashBoomToDrift verifies the Option A wiring: crash/boom
// markets are answered by the drift strategy, bypassing indicators/consensus.
func TestCombinedRoutesCrashBoomToDrift(t *testing.T) {
	s := NewCombinedStrategy(types.StrategyConfig{MinConfidence: 0.5})

	ticks := make([]types.Tick, 30)
	for i := range ticks {
		ticks[i] = types.Tick{Price: 100 + float64(i), Timestamp: time.Unix(int64(i), 0)}
	}

	if pc := s.GeneratePrediction("crash_500_1s", ticks, 60); pc.Direction != "UP" {
		t.Errorf("combined crash = %s, want UP (drift)", pc.Direction)
	}
	if pb := s.GeneratePrediction("boom_500_1s", ticks, 60); pb.Direction != "DOWN" {
		t.Errorf("combined boom = %s, want DOWN (drift)", pb.Direction)
	}
}

// TestCombinedLeavesOtherMarketsAlone ensures volatility/forex are NOT routed
// to the drift strategy (they keep the indicator/consensus path).
func TestCombinedLeavesOtherMarketsAlone(t *testing.T) {
	s := NewCombinedStrategy(types.StrategyConfig{MinConfidence: 0.5})

	ticks := make([]types.Tick, 60)
	for i := range ticks {
		ticks[i] = types.Tick{Price: 100 + float64(i%7), Timestamp: time.Unix(int64(i), 0)}
	}

	// A volatility market must not be force-answered by the drift; it goes
	// through the normal path (may be NONE with little/flat data, but not the
	// drift's forced UP/DOWN with 0.90 confidence and "[drift]" reason).
	pv := s.GeneratePrediction("volatility_75_1s", ticks, 60)
	if strings.HasPrefix(pv.Reason, "[drift]") {
		t.Errorf("volatility market was routed to drift: %s", pv.Reason)
	}
}

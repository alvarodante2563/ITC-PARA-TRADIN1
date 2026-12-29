package indicators

import (
	"math"
	"testing"

	"otc-predictor/pkg/types"
)

func ticksFromPrices(prices ...float64) []types.Tick {
	out := make([]types.Tick, len(prices))
	for i, p := range prices {
		out[i] = types.Tick{Price: p}
	}
	return out
}

func TestRSIAllGains(t *testing.T) {
	// Strictly increasing series: no losses -> RSI must be 100.
	ticks := ticksFromPrices(1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20)
	got := CalculateRSI(ticks, 14)
	if math.Abs(got-100) > 1e-9 {
		t.Fatalf("RSI on monotonic increase = %v, want 100", got)
	}
}

func TestRSIAllLosses(t *testing.T) {
	ticks := ticksFromPrices(20, 19, 18, 17, 16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1)
	got := CalculateRSI(ticks, 14)
	if math.Abs(got) > 1e-9 {
		t.Fatalf("RSI on monotonic decrease = %v, want 0", got)
	}
}

func TestRSIInsufficientData(t *testing.T) {
	got := CalculateRSI(ticksFromPrices(1, 2, 3), 14)
	if got != 50 {
		t.Fatalf("RSI with insufficient data = %v, want 50 (neutral)", got)
	}
}

func TestEMAConstantSeries(t *testing.T) {
	ticks := ticksFromPrices(5, 5, 5, 5, 5, 5, 5, 5, 5, 5)
	got := CalculateEMA(ticks, 9)
	if math.Abs(got-5) > 1e-9 {
		t.Fatalf("EMA of constant series = %v, want 5", got)
	}
}

func TestEMAKnownValues(t *testing.T) {
	// SMA seed then EMA: prices 1..10, period 3.
	// Seed SMA(1,2,3)=2; mult=2/(3+1)=0.5
	// EMA4=(4-2)*0.5+2=3; EMA5=(5-3)*0.5+3=4; ... follow the recursion.
	ticks := ticksFromPrices(1, 2, 3, 4, 5, 6, 7, 8, 9, 10)
	got := CalculateEMA(ticks, 3)
	want := 2.0
	mult := 0.5
	for _, p := range []float64{4, 5, 6, 7, 8, 9, 10} {
		want = (p-want)*mult + want
	}
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("EMA = %v, want %v", got, want)
	}
}

func TestMomentumFractional(t *testing.T) {
	// 100 -> 101 over the momentum period: +1% expressed as 0.01.
	prices := make([]float64, 12)
	for i := range prices {
		prices[i] = 100
	}
	prices[len(prices)-11] = 100
	prices[len(prices)-1] = 101
	got := CalculateMomentum(ticksFromPrices(prices...), 10)
	if math.Abs(got-0.01) > 1e-9 {
		t.Fatalf("momentum = %v, want 0.01 (fractional)", got)
	}
}

func TestVolatilityConstantIsZero(t *testing.T) {
	ticks := ticksFromPrices(7, 7, 7, 7, 7, 7, 7, 7, 7, 7)
	if got := CalculateVolatility(ticks, 5); got != 0 {
		t.Fatalf("volatility of constant series = %v, want 0", got)
	}
}

func TestVolatilityRelative(t *testing.T) {
	// Alternating 100 / 101: mean 100.5, population stdDev 0.5 -> rel ≈ 0.004975
	ticks := ticksFromPrices(100, 101, 100, 101, 100, 101, 100, 101, 100, 101)
	got := CalculateVolatility(ticks, 10)
	want := 0.5 / 100.5
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("relative volatility = %v, want %v", got, want)
	}
}

func TestTrendStrengthTrendingVersusNoise(t *testing.T) {
	strongTrend := make([]float64, 40)
	for i := range strongTrend {
		strongTrend[i] = 100 + float64(i)*2 // steady uptrend
	}
	noise := make([]float64, 40)
	for i := range noise {
		if i%2 == 0 {
			noise[i] = 100
		} else {
			noise[i] = 101
		}
	}

	trendADX := CalculateTrendStrength(ticksFromPrices(strongTrend...), 9, 21, 50)
	noiseADX := CalculateTrendStrength(ticksFromPrices(noise...), 9, 21, 50)

	if trendADX <= noiseADX {
		t.Fatalf("ADX(strong trend)=%v should exceed ADX(noise)=%v", trendADX, noiseADX)
	}
	if trendADX < 0 || trendADX > 1 {
		t.Fatalf("TrendStrength must be normalized to 0..1, got %v", trendADX)
	}
}

func TestTrendStrengthInsufficientData(t *testing.T) {
	if got := CalculateTrendStrength(ticksFromPrices(1, 2, 3), 9, 21, 50); got != 0 {
		t.Fatalf("TrendStrength with insufficient data = %v, want 0", got)
	}
}

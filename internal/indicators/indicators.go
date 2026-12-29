package indicators

import (
	"math"
	"otc-predictor/internal/candles"
	"otc-predictor/pkg/types"
)

// CalculateRSI calculates the Relative Strength Index using Wilder's smoothing.
// It needs at least period+1 closes; with less data it returns 50 (neutral)
// instead of manufacturing an extreme value.
func CalculateRSI(ticks []types.Tick, period int) float64 {
	if period < 1 {
		period = 14
	}
	if len(ticks) < period+1 {
		return 50.0
	}

	gains := 0.0
	losses := 0.0
	for i := 1; i <= period; i++ {
		change := ticks[i].Price - ticks[i-1].Price
		if change > 0 {
			gains += change
		} else {
			losses += -change
		}
	}

	avgGain := gains / float64(period)
	avgLoss := losses / float64(period)

	for i := period + 1; i < len(ticks); i++ {
		change := ticks[i].Price - ticks[i-1].Price
		gain, loss := 0.0, 0.0
		if change > 0 {
			gain = change
		} else {
			loss = -change
		}
		avgGain = (avgGain*float64(period-1) + gain) / float64(period)
		avgLoss = (avgLoss*float64(period-1) + loss) / float64(period)
	}

	if avgLoss == 0 {
		if avgGain == 0 {
			return 50.0
		}
		return 100.0
	}

	rs := avgGain / avgLoss
	return 100.0 - 100.0/(1.0+rs)
}

// CalculateEMA calculates the Exponential Moving Average over the whole series,
// seeded with the SMA of the first `period` values. With fewer than `period`
// points it returns the SMA of the available points.
func CalculateEMA(ticks []types.Tick, period int) float64 {
	if len(ticks) == 0 {
		return 0
	}
	if period < 1 {
		period = 1
	}

	if len(ticks) < period {
		sum := 0.0
		for _, tick := range ticks {
			sum += tick.Price
		}
		return sum / float64(len(ticks))
	}

	sum := 0.0
	for i := 0; i < period; i++ {
		sum += ticks[i].Price
	}
	ema := sum / float64(period)
	multiplier := 2.0 / float64(period+1)

	for i := period; i < len(ticks); i++ {
		ema = (ticks[i].Price-ema)*multiplier + ema
	}

	return ema
}

// CalculateSMA calculates Simple Moving Average
func CalculateSMA(ticks []types.Tick, period int) float64 {
	if len(ticks) == 0 {
		return 0
	}

	if len(ticks) < period {
		period = len(ticks)
	}

	sum := 0.0
	for i := len(ticks) - period; i < len(ticks); i++ {
		sum += ticks[i].Price
	}

	return sum / float64(period)
}

// BollingerBands holds BB values
type BollingerBands struct {
	Upper  float64
	Middle float64
	Lower  float64
}

// CalculateBollingerBands calculates Bollinger Bands
// ✅ RELAXED: Works with minimal data
func CalculateBollingerBands(ticks []types.Tick, period int, stdDev float64) BollingerBands {
	if len(ticks) == 0 {
		return BollingerBands{Upper: 0, Middle: 0, Lower: 0}
	}

	// ✅ RELAXED: Use less data if needed (was required full period)
	actualPeriod := period
	if len(ticks) < period {
		actualPeriod = len(ticks)
		if actualPeriod < 5 {
			// Not enough data - return wide bands
			currentPrice := ticks[len(ticks)-1].Price
			return BollingerBands{
				Upper:  currentPrice * 1.03,
				Middle: currentPrice,
				Lower:  currentPrice * 0.97,
			}
		}
	}

	// Calculate middle band (SMA)
	middle := CalculateSMA(ticks, actualPeriod)

	// Calculate standard deviation
	sum := 0.0
	for i := len(ticks) - actualPeriod; i < len(ticks); i++ {
		diff := ticks[i].Price - middle
		sum += diff * diff
	}
	stdDeviation := math.Sqrt(sum / float64(actualPeriod))

	return BollingerBands{
		Upper:  middle + (stdDeviation * stdDev),
		Middle: middle,
		Lower:  middle - (stdDeviation * stdDev),
	}
}

// CalculateBBPosition calculates position relative to BB (-1 to 1)
func CalculateBBPosition(price float64, bb BollingerBands) float64 {
	if bb.Upper == bb.Lower {
		return 0
	}

	// Normalize to -1 (at lower) to 1 (at upper)
	position := (price - bb.Middle) / (bb.Upper - bb.Middle)

	// Clamp to -1 to 1
	if position > 1 {
		position = 1
	} else if position < -1 {
		position = -1
	}

	return position
}

// CalculateVolatility returns the relative standard deviation of the last
// `period` closes (stdDev / mean). Being dimensionless it can be compared
// across markets with very different price scales (EURUSD vs USDJPY etc.).
func CalculateVolatility(ticks []types.Tick, period int) float64 {
	if len(ticks) < 2 {
		return 0
	}
	if period < 2 {
		period = 2
	}

	actualPeriod := period
	if len(ticks) < period {
		actualPeriod = len(ticks)
	}
	start := len(ticks) - actualPeriod

	mean := 0.0
	for i := start; i < len(ticks); i++ {
		mean += ticks[i].Price
	}
	mean /= float64(actualPeriod)
	if mean == 0 {
		return 0
	}

	variance := 0.0
	for i := start; i < len(ticks); i++ {
		diff := ticks[i].Price - mean
		variance += diff * diff
	}
	variance /= float64(actualPeriod)

	return math.Sqrt(variance) / math.Abs(mean)
}

// CalculateMomentum returns the fractional price change over the last `period`
// intervals (0.005 = +0.5%). Strategy thresholds are expressed as fractions too.
func CalculateMomentum(ticks []types.Tick, period int) float64 {
	if len(ticks) < 2 {
		return 0
	}
	if period < 1 {
		period = 1
	}

	actualPeriod := period
	if len(ticks)-1 < actualPeriod {
		actualPeriod = len(ticks) - 1
	}

	currentPrice := ticks[len(ticks)-1].Price
	pastPrice := ticks[len(ticks)-1-actualPeriod].Price

	if pastPrice == 0 {
		return 0
	}

	return (currentPrice - pastPrice) / pastPrice
}

// CalculateTrendStrength returns a normalized ADX (Average Directional Index)
// on close-to-close changes using Wilder smoothing. Result is 0..1
// (e.g. 0.25 = ADX 25). The ema parameters are kept for API compatibility.
func CalculateTrendStrength(ticks []types.Tick, _ int, _ int, _ int) float64 {
	const period = 14
	n := len(ticks)
	if n < period+2 {
		return 0
	}

	tr, plusDM, minusDM := 0.0, 0.0, 0.0
	for i := 1; i <= period; i++ {
		change := ticks[i].Price - ticks[i-1].Price
		tr += math.Abs(change)
		if change > 0 {
			plusDM += change
		} else {
			minusDM += -change
		}
	}

	calcDX := func() float64 {
		if tr == 0 {
			return 0
		}
		plusDI := 100 * plusDM / tr
		minusDI := 100 * minusDM / tr
		sum := plusDI + minusDI
		if sum == 0 {
			return 0
		}
		return 100 * math.Abs(plusDI-minusDI) / sum
	}

	dxValues := []float64{calcDX()}
	for i := period + 1; i < n; i++ {
		change := ticks[i].Price - ticks[i-1].Price
		tr = tr - tr/float64(period) + math.Abs(change)
		if change > 0 {
			plusDM = plusDM - plusDM/float64(period) + change
			minusDM = minusDM - minusDM/float64(period)
		} else {
			plusDM = plusDM - plusDM/float64(period)
			minusDM = minusDM - minusDM/float64(period) + (-change)
		}
		dxValues = append(dxValues, calcDX())
	}

	k := period
	if len(dxValues) < k {
		k = len(dxValues)
	}
	sumDX := 0.0
	for i := 0; i < k; i++ {
		sumDX += dxValues[i]
	}
	adx := sumDX / float64(k)
	for i := k; i < len(dxValues); i++ {
		adx = (adx*float64(period-1) + dxValues[i]) / float64(period)
	}

	if adx > 100 {
		adx = 100
	}
	if adx < 0 {
		adx = 0
	}
	return adx / 100.0
}

// CalculateAllIndicators calculates all indicators with custom config
func CalculateAllIndicators(ticks []types.Tick, config types.StrategyConfig) types.Indicators {
	if len(ticks) == 0 {
		return types.Indicators{}
	}

	currentPrice := ticks[len(ticks)-1].Price
	bb := CalculateBollingerBands(ticks, config.BBPeriod, config.BBStdDev)

	return types.Indicators{
		RSI:           CalculateRSI(ticks, config.RSIPeriod),
		EMA9:          CalculateEMA(ticks, config.EMAFast),
		EMA21:         CalculateEMA(ticks, config.EMASlow),
		EMA50:         CalculateEMA(ticks, config.EMATrend),
		BBUpper:       bb.Upper,
		BBMiddle:      bb.Middle,
		BBLower:       bb.Lower,
		BBPosition:    CalculateBBPosition(currentPrice, bb),
		Volatility:    CalculateVolatility(ticks, 20),
		Momentum:      CalculateMomentum(ticks, 10),
		TrendStrength: CalculateTrendStrength(ticks, config.EMAFast, config.EMASlow, config.EMATrend),
	}
}

// CalculateAllIndicatorsWithTimeframe calculates indicators with timeframe-aware config
func CalculateAllIndicatorsWithTimeframe(ticks []types.Tick, tfConfig candles.TimeframeConfig) types.Indicators {
	if len(ticks) == 0 {
		return types.Indicators{}
	}

	currentPrice := ticks[len(ticks)-1].Price
	bb := CalculateBollingerBands(ticks, 20, 2.0)

	return types.Indicators{
		RSI:           CalculateRSI(ticks, tfConfig.RSIPeriod),
		EMA9:          CalculateEMA(ticks, tfConfig.EMAFast),
		EMA21:         CalculateEMA(ticks, tfConfig.EMASlow),
		EMA50:         CalculateEMA(ticks, tfConfig.EMATrend),
		BBUpper:       bb.Upper,
		BBMiddle:      bb.Middle,
		BBLower:       bb.Lower,
		BBPosition:    CalculateBBPosition(currentPrice, bb),
		Volatility:    CalculateVolatility(ticks, 20),
		Momentum:      CalculateMomentum(ticks, 10),
		TrendStrength: CalculateTrendStrength(ticks, tfConfig.EMAFast, tfConfig.EMASlow, tfConfig.EMATrend),
	}
}

// DetectPattern detects chart patterns
func DetectPattern(ticks []types.Tick) string {
	if len(ticks) < 5 {
		return "insufficient_data"
	}

	recent := ticks[len(ticks)-5:]

	// Double bottom
	if recent[0].Price < recent[1].Price &&
		recent[1].Price > recent[2].Price &&
		recent[2].Price < recent[3].Price &&
		recent[3].Price > recent[4].Price &&
		math.Abs(recent[0].Price-recent[2].Price) < recent[0].Price*0.001 {
		return "double_bottom"
	}

	// Double top
	if recent[0].Price > recent[1].Price &&
		recent[1].Price < recent[2].Price &&
		recent[2].Price > recent[3].Price &&
		recent[3].Price < recent[4].Price &&
		math.Abs(recent[0].Price-recent[2].Price) < recent[0].Price*0.001 {
		return "double_top"
	}

	// Strong uptrend
	upCount := 0
	for i := 1; i < len(recent); i++ {
		if recent[i].Price > recent[i-1].Price {
			upCount++
		}
	}
	if upCount >= 4 {
		return "strong_uptrend"
	}

	// Strong downtrend
	if upCount == 0 {
		return "strong_downtrend"
	}

	return "consolidation"
}

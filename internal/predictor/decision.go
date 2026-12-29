package predictor

import (
	"strconv"
	"strings"
	"time"

	"otc-predictor/internal/persistence"
)

// Decision is a VIABILITY report for a market+duration. Decision-support only:
// it never executes and never "forbids" — it reports whether opening a trade has
// positive mathematical expectancy, and the user decides.
type Decision struct {
	Market          string    `json:"market"`
	MarketType      string    `json:"market_type"`
	Duration        int       `json:"duration"`
	Action          string    `json:"action"` // "UP" | "DOWN" | "NONE" (NONE if not viable)
	Viable          bool      `json:"viable"` // positive expectancy + strong stable drift?
	Direction       string    `json:"drift_direction"`
	Probability     float64   `json:"probability"` // % drift rate in the direction (gross)
	BreakEven       float64   `json:"break_even"`  // % win rate needed to break even (given payout)
	Expectancy      float64   `json:"expectancy"`  // EV per 1 unit staked (>0 = profitable on average)
	PayoutRate      float64   `json:"payout_rate"` // assumed payout used for EV/break-even
	EvaluatedPoints int       `json:"evaluated_points"`
	StableDays      int       `json:"stable_days"`
	TotalDays       int       `json:"total_days"`
	Reasons         []string  `json:"reasons"`
	Caveats         []string  `json:"caveats"`
	GeneratedAt     time.Time `json:"generated_at"`
}

// Thresholds for a viable structural-drift edge.
const (
	defaultDecisionPayout = 0.85 // assumed payout for EV/break-even (verify the real one)
	decisionMinProb       = 70.0 // min drift rate (%) to consider a strong edge
	decisionMinDayProb    = 65.0 // min per-day rate to count a day as stable
	decisionMinDayRatio   = 0.80 // min fraction of stable days
	decisionMinSample     = 100  // min evaluated points
)

func itoa(n int) string { return strconv.Itoa(n) }

func ftoa(f float64) string { return strconv.FormatFloat(f, 'f', 1, 64) }

func ftoa2(f float64) string { return strconv.FormatFloat(f, 'f', 2, 64) }

// Decide produces a deterministic viability report from the persisted candle
// history. It is data-driven (structural drift): crash/boom have a strong,
// stable drift (viable); markets without one (e.g. volatility ~50%) report
// not viable (negative expectancy). The user always makes the final decision.
func Decide(db *persistence.DB, market string, duration int) Decision {
	market = strings.Clone(market)
	marketType := getMarketTypeHelper(market)
	payout := defaultDecisionPayout
	d := Decision{
		Market:      market,
		MarketType:  marketType,
		Duration:    duration,
		Action:      "NONE",
		Reasons:     []string{},
		Caveats:     []string{},
		PayoutRate:  payout,
		BreakEven:   100.0 / (1.0 + payout),
		GeneratedAt: time.Now().UTC(),
	}

	if db == nil {
		d.Reasons = append(d.Reasons, "persistencia desactivada: sin histórico para validar")
		return d
	}

	drift, err := AnalyzeDrift(db, market, duration)
	if err != nil {
		d.Reasons = append(d.Reasons, "error al analizar deriva: "+err.Error())
		return d
	}

	d.EvaluatedPoints = drift.EvaluatedPoints
	d.TotalDays = len(drift.ByDay)

	// Probability in the drift direction.
	dir := drift.DriftDirection
	prob := drift.DownRate
	if dir == "UP" {
		prob = drift.UpRate
	}
	d.Direction = dir
	d.Probability = prob

	// Stability: fraction of days whose drift-direction rate clears the floor.
	stable := 0
	for _, day := range drift.ByDay {
		rate := day.DownRate
		if dir == "UP" {
			rate = day.UpRate
		}
		if rate >= decisionMinDayProb {
			stable++
		}
	}
	d.StableDays = stable
	dayRatio := 0.0
	if d.TotalDays > 0 {
		dayRatio = float64(stable) / float64(d.TotalDays)
	}

	// Expectancy per 1 unit staked: EV = p*payout − (1−p).
	p := prob / 100.0
	d.Expectancy = p*payout - (1.0 - p)

	// Viability: strong + stable drift, sufficient sample, positive expectancy.
	sufficient := drift.EvaluatedPoints >= decisionMinSample
	d.Viable = sufficient && prob >= decisionMinProb && dayRatio >= decisionMinDayRatio && d.Expectancy > 0

	if d.Viable {
		d.Action = dir // UP or DOWN
		d.Reasons = append(d.Reasons,
			"deriva estructural "+dir+" del "+ftoa(prob)+"% en histórico completo",
			"estable en "+itoa(stable)+"/"+itoa(d.TotalDays)+" días (umbral "+ftoa(decisionMinDayProb)+"%)",
			"expectativa positiva: "+ftoa2(d.Expectancy)+" por unidad apostada (payout "+ftoa2(payout)+")")
	} else {
		switch {
		case !sufficient:
			d.Reasons = append(d.Reasons, "muestra insuficiente (puntos evaluados < "+itoa(decisionMinSample)+")")
		case prob < decisionMinProb:
			d.Reasons = append(d.Reasons, "sin deriva estructural fuerte ("+ftoa(prob)+"% < "+ftoa(decisionMinProb)+"%): la dirección es ~azar")
		case dayRatio < decisionMinDayRatio:
			d.Reasons = append(d.Reasons, "deriva inestable entre días ("+ftoa(dayRatio*100)+"% de días estables)")
		default:
			d.Reasons = append(d.Reasons, "expectativa negativa ("+ftoa2(d.Expectancy)+" por unidad): el win rate no supera el break-even")
		}
	}

	// Universal caveats (honesty).
	d.Caveats = append(d.Caveats,
		"probabilidad = deriva bruta (cierres); el neto con spread es ~1-4 pts menor",
		"EV y break-even usan payout asumido "+ftoa(payout)+"; verifica el payout real en Deriv",
		"los spikes son pérdidas inherenciales, no filtrables",
		"histórico ≠ futuro; esto es un reporte de viabilidad, la decisión y la entrada son tuyas",
	)

	return d
}

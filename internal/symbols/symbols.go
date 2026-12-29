// Package symbols centralizes the mapping between internal market names and
// Deriv trading symbols. It is the single source of truth used by the
// collector, the payout client and any validation logic.
package symbols

var marketToSymbol = map[string]string{
	// Synthetic indices (11)
	"volatility_10_1s":  "1HZ10V",
	"volatility_25_1s":  "1HZ25V",
	"volatility_50_1s":  "1HZ50V",
	"volatility_75_1s":  "1HZ75V",
	"volatility_100_1s": "1HZ100V",
	"crash_300_1s":      "CRASH300N",
	"crash_500_1s":      "CRASH500",
	"crash_1000_1s":     "CRASH1000",
	"boom_300_1s":       "BOOM300N",
	"boom_500_1s":       "BOOM500",
	"boom_1000_1s":      "BOOM1000",

	// Forex pairs - USD majors
	"frxEURUSD": "frxEURUSD",
	"frxGBPUSD": "frxGBPUSD",
	"frxUSDJPY": "frxUSDJPY",
	"frxUSDCHF": "frxUSDCHF",
	"frxUSDCAD": "frxUSDCAD",
	"frxAUDUSD": "frxAUDUSD",
	"frxNZDUSD": "frxNZDUSD",
	"frxUSDNOK": "frxUSDNOK",

	// EUR cross pairs
	"frxEURGBP": "frxEURGBP",
	"frxEURJPY": "frxEURJPY",
	"frxEURCHF": "frxEURCHF",
	"frxEURCAD": "frxEURCAD",
	"frxEURAUD": "frxEURAUD",
	"frxEURNZD": "frxEURNZD",
	"frxEURNOK": "frxEURNOK",

	// GBP cross pairs
	"frxGBPJPY": "frxGBPJPY",
	"frxGBPCHF": "frxGBPCHF",
	"frxGBPCAD": "frxGBPCAD",
	"frxGBPAUD": "frxGBPAUD",
	"frxGBPNZD": "frxGBPNZD",
	"frxGBPNOK": "frxGBPNOK",

	// AUD cross pairs
	"frxAUDJPY": "frxAUDJPY",
	"frxAUDCAD": "frxAUDCAD",
	"frxAUDCHF": "frxAUDCHF",
	"frxAUDNZD": "frxAUDNZD",

	// Other cross pairs
	"frxNZDJPY": "frxNZDJPY",
	"frxCADJPY": "frxCADJPY",
	"frxCHFJPY": "frxCHFJPY",
}

var symbolToMarket map[string]string

func init() {
	symbolToMarket = make(map[string]string, len(marketToSymbol))
	for market, symbol := range marketToSymbol {
		symbolToMarket[symbol] = market
	}
}

// ToSymbol converts an internal market name to its Deriv symbol.
// Unknown markets are returned unchanged.
func ToSymbol(market string) string {
	if symbol, ok := marketToSymbol[market]; ok {
		return symbol
	}
	return market
}

// ToMarket converts a Deriv symbol to its internal market name.
// Unknown symbols are returned unchanged.
func ToMarket(symbol string) string {
	if market, ok := symbolToMarket[symbol]; ok {
		return market
	}
	return symbol
}

// Known returns true if the market has a registered Deriv symbol.
func Known(market string) bool {
	_, ok := marketToSymbol[market]
	return ok
}

// All returns every known market name.
func All() []string {
	out := make([]string, 0, len(marketToSymbol))
	for market := range marketToSymbol {
		out = append(out, market)
	}
	return out
}

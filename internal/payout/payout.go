// Package payout fetches real option payouts from the Deriv API and caches
// them, so the backtest and the live tracker use tradeable economics instead
// of a hardcoded assumption.
//
// Proposal is a WebSocket operation in the current Deriv API (the legacy REST
// endpoint is no longer served), so the provider dials the same public WS
// endpoint used for ticks and sends one proposal request per cache miss.
package payout

import (
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"

	"otc-predictor/internal/symbols"
	"otc-predictor/pkg/types"

	"github.com/gorilla/websocket"
)

// SourceReal marks rates obtained from the Deriv API.
const SourceReal = "deriv_proposal"

// SourceConfig marks the configured fallback rate.
const SourceConfig = "config_fallback"

type cachedEntry struct {
	rate      float64
	source    string
	fetchedAt time.Time
}

// Provider resolves the net payout rate (profit per unit staked) for a
// market+duration, preferring real Deriv proposal data.
type Provider struct {
	wsURL    string
	stake    float64
	currency string
	enabled  bool
	ttl      time.Duration
	fallback float64

	mu    sync.Mutex
	cache map[string]cachedEntry
}

// NewProvider builds a payout provider from the backtest configuration and
// the data source WebSocket URL.
func NewProvider(cfg types.BacktestConfig, wsURL string) *Provider {
	stake := cfg.Stake
	if stake <= 0 {
		stake = 10
	}
	fallback := cfg.PayoutRate
	if fallback <= 0 || fallback >= 1 {
		fallback = 0.85
	}
	ttl := time.Duration(cfg.PayoutTTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	currency := cfg.Currency
	if currency == "" {
		currency = "USD"
	}
	return &Provider{
		wsURL:    wsURL,
		stake:    stake,
		currency: currency,
		enabled:  cfg.RealPayout,
		ttl:      ttl,
		fallback: fallback,
		cache:    make(map[string]cachedEntry),
	}
}

// RateFor returns the net payout rate for a market and duration (seconds).
// The second return value is the source: "deriv_proposal" (real) or
// "config_fallback" (assumption).
func (p *Provider) RateFor(market string, duration int) (rate float64, source string) {
	key := fmt.Sprintf("%s|%d", market, duration)

	p.mu.Lock()
	if entry, ok := p.cache[key]; ok && time.Since(entry.fetchedAt) < p.ttl {
		p.mu.Unlock()
		return entry.rate, entry.source
	}
	p.mu.Unlock()

	if p.enabled && p.wsURL != "" {
		if fetched, ok := p.fetch(key, market, duration); ok {
			p.mu.Lock()
			p.cache[key] = fetched
			p.mu.Unlock()
			return fetched.rate, fetched.source
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fallback, SourceConfig
}

// proposalResponse is the relevant part of a Deriv WS proposal reply.
type proposalResponse struct {
	MsgType  string `json:"msg_type"`
	Proposal struct {
		AskPrice float64 `json:"ask_price"`
		Payout   float64 `json:"payout"`
	} `json:"proposal"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// fetch performs a one-shot WebSocket proposal request. It tries seconds
// first (synthetics), then minutes (durations divisible by 60).
func (p *Provider) fetch(key, market string, duration int) (cachedEntry, bool) {
	symbol := symbols.ToSymbol(market)

	attempts := []struct {
		unit string
		val  int
	}{{"s", duration}}
	if duration >= 60 && duration%60 == 0 {
		attempts = append(attempts, struct {
			unit string
			val  int
		}{"m", duration / 60})
	}

	for _, attempt := range attempts {
		entry, ok := p.tryProposal(symbol, attempt.unit, attempt.val)
		if ok {
			return entry, true
		}
	}

	log.Printf("⚠️ payout: no real proposal for %s (%ds); using configured fallback", market, duration)
	return cachedEntry{}, false
}

func (p *Provider) tryProposal(symbol, unit string, val int) (cachedEntry, bool) {
	dialer := websocket.DefaultDialer
	conn, _, err := dialer.Dial(p.wsURL, nil)
	if err != nil {
		return cachedEntry{}, false
	}
	defer conn.Close()
	deadline := time.Now().Add(8 * time.Second)
	_ = conn.SetReadDeadline(deadline)
	_ = conn.SetWriteDeadline(deadline)

	req := map[string]interface{}{
		"proposal":          1,
		"contract_type":     "CALL",
		"currency":          p.currency,
		"amount":            p.stake,
		"duration":          val,
		"duration_unit":     unit,
		"underlying_symbol": symbol,
		"basis":             "stake",
	}
	if err := conn.WriteJSON(req); err != nil {
		return cachedEntry{}, false
	}

	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return cachedEntry{}, false
		}

		var resp proposalResponse
		if err := json.Unmarshal(data, &resp); err != nil {
			continue
		}
		if resp.MsgType != "proposal" {
			continue
		}
		if resp.Error != nil || resp.Proposal.Payout <= 0 {
			return cachedEntry{}, false
		}

		// payout is the gross return on a win; net rate = payout/stake - 1.
		rate := resp.Proposal.Payout/p.stake - 1.0
		if rate <= 0 || rate >= 2 {
			return cachedEntry{}, false
		}
		return cachedEntry{rate: rate, source: SourceReal, fetchedAt: time.Now()}, true
	}
}

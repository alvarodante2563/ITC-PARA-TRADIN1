// Package persistence provides an optional SQLite-backed durability layer for
// ticks, aggregated candles, pending predictions and trade results.
//
// Design notes:
//   - A single writer goroutine consumes a buffered queue and batches inserts
//     inside transactions, so the tick hot path never blocks on disk I/O.
//   - INSERT OR IGNORE deduplicates replayed ticks after reconnects.
//   - All times are stored as UTC unix epochs (exchange event time).
package persistence

import (
	"database/sql"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"

	"otc-predictor/pkg/types"
)

const (
	batchSize     = 500
	flushInterval = 1 * time.Second
	queueCapacity = 200000
)

// DB wraps the SQLite connection and the asynchronous tick writer.
type DB struct {
	sql   *sql.DB
	queue chan types.Tick

	queued  atomic.Int64
	written atomic.Int64
	dropped atomic.Int64

	stopOnce sync.Once
	closed   chan struct{}
	wg       sync.WaitGroup
}

// Open opens (creating it if needed) the SQLite database at path and ensures
// the schema exists. WAL mode keeps reads non-blocking while writing.
func Open(path string) (*DB, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create db directory: %w", err)
		}
	}

	dsn := path + "?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)"
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// modernc sqlite: limit to a single writer connection to avoid lock churn.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	if err := sqlDB.Ping(); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}

	if err := ensureSchema(sqlDB); err != nil {
		sqlDB.Close()
		return nil, err
	}

	db := &DB{
		sql:    sqlDB,
		queue:  make(chan types.Tick, queueCapacity),
		closed: make(chan struct{}),
	}
	db.wg.Add(1)
	go db.writerLoop()
	return db, nil
}

func ensureSchema(db *sql.DB) error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS ticks (
			market      TEXT NOT NULL,
			epoch       INTEGER NOT NULL,
			price       REAL NOT NULL,
			bid         REAL NOT NULL DEFAULT 0,
			ask         REAL NOT NULL DEFAULT 0,
			received_at INTEGER NOT NULL DEFAULT 0,
			UNIQUE(market, epoch, price, bid, ask)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_ticks_market_epoch ON ticks(market, epoch)`,
		`CREATE TABLE IF NOT EXISTS candles (
			market         TEXT NOT NULL,
			period_seconds INTEGER NOT NULL,
			open_time      INTEGER NOT NULL,
			open           REAL NOT NULL,
			high           REAL NOT NULL,
			low            REAL NOT NULL,
			close          REAL NOT NULL,
			volume         REAL NOT NULL DEFAULT 0,
			PRIMARY KEY (market, period_seconds, open_time)
		)`,
		`CREATE TABLE IF NOT EXISTS pending_predictions (
			id           TEXT PRIMARY KEY,
			market       TEXT NOT NULL,
			market_type  TEXT NOT NULL DEFAULT '',
			duration     INTEGER NOT NULL,
			direction    TEXT NOT NULL,
			confidence   REAL NOT NULL DEFAULT 0,
			signal_epoch INTEGER NOT NULL,
			entry_epoch  INTEGER NOT NULL DEFAULT 0,
			entry_price  REAL NOT NULL DEFAULT 0,
			entry_bid    REAL NOT NULL DEFAULT 0,
			entry_ask    REAL NOT NULL DEFAULT 0,
			expiry_epoch INTEGER NOT NULL,
			payout_rate  REAL NOT NULL DEFAULT 0,
			payout_source TEXT NOT NULL DEFAULT '',
			status       TEXT NOT NULL DEFAULT 'open',
			created_at   INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_pending_market ON pending_predictions(market, status)`,
		`CREATE TABLE IF NOT EXISTS trade_results (
			prediction_id TEXT PRIMARY KEY,
			market         TEXT NOT NULL,
			market_type    TEXT NOT NULL DEFAULT '',
			direction      TEXT NOT NULL,
			entry_price    REAL NOT NULL,
			exit_price     REAL NOT NULL,
			entry_epoch    INTEGER NOT NULL,
			exit_epoch     INTEGER NOT NULL,
			entry_bid      REAL NOT NULL DEFAULT 0,
			entry_ask      REAL NOT NULL DEFAULT 0,
			exit_bid       REAL NOT NULL DEFAULT 0,
			exit_ask       REAL NOT NULL DEFAULT 0,
			spread_used    INTEGER NOT NULL DEFAULT 0,
			payout_rate    REAL NOT NULL DEFAULT 0,
			payout_source  TEXT NOT NULL DEFAULT '',
			duration       INTEGER NOT NULL,
			confidence     REAL NOT NULL DEFAULT 0,
			won            INTEGER NOT NULL,
			profit_loss    REAL NOT NULL,
			price_change   REAL NOT NULL,
			closed_at      INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_results_market_closed ON trade_results(market, closed_at)`,
	}
	for _, stmt := range statements {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("ensure schema: %w", err)
		}
	}
	return nil
}

// QueueTick enqueues a tick for asynchronous persistence. It never blocks; if
// the queue is full the tick is dropped and counted (disk behind, data loss
// accepted by design).
func (d *DB) QueueTick(tick types.Tick) {
	d.queued.Add(1)
	select {
	case d.queue <- tick:
	case <-d.closed:
		d.dropped.Add(1)
	default:
		d.dropped.Add(1)
	}
}

func (d *DB) writerLoop() {
	defer d.wg.Done()

	buf := make([]types.Tick, 0, batchSize)
	flush := func() {
		if len(buf) == 0 {
			return
		}
		if err := d.insertTicks(buf); err != nil {
			log.Printf("❌ persistence: tick batch failed: %v", err)
		} else {
			d.written.Add(int64(len(buf)))
		}
		buf = buf[:0]
	}

	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()

	for {
		select {
		case tick := <-d.queue:
			buf = append(buf, tick)
			if len(buf) >= batchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-d.closed:
			// Drain whatever is left, then exit.
		drain:
			for {
				select {
				case tick := <-d.queue:
					buf = append(buf, tick)
					if len(buf) >= batchSize {
						flush()
					}
				default:
					break drain
				}
			}
			flush()
			return
		}
	}
}

func (d *DB) insertTicks(ticks []types.Tick) error {
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit

	stmt, err := tx.Prepare(`INSERT OR IGNORE INTO ticks (market, epoch, price, bid, ask, received_at) VALUES (?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, t := range ticks {
		if _, err := stmt.Exec(t.Market, t.Epoch, t.Price, t.Bid, t.Ask, t.ReceivedAt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Stop drains the queue, waits for the writer and closes the database.
func (d *DB) Stop() {
	d.stopOnce.Do(func() {
		close(d.closed)
		d.wg.Wait()
		if err := d.sql.Close(); err != nil {
			log.Printf("❌ persistence: close: %v", err)
		}
		log.Printf("💾 persistence: stopped (queued=%d written=%d dropped=%d)",
			d.queued.Load(), d.written.Load(), d.dropped.Load())
	})
}

// Counters returns writer statistics for the metrics endpoint.
func (d *DB) Counters() (queued, written, dropped int64, queueLen int) {
	return d.queued.Load(), d.written.Load(), d.dropped.Load(), len(d.queue)
}

// SizeBytes returns the database file size (best effort, WAL ignored).
func (d *DB) SizeBytes(path string) int64 {
	if st, err := os.Stat(path); err == nil {
		return st.Size()
	}
	return 0
}

// LoadRecentTicks returns the most recent `limit` ticks for a market in
// chronological order, for startup warm-up.
func (d *DB) LoadRecentTicks(market string, limit int) ([]types.Tick, error) {
	rows, err := d.sql.Query(
		`SELECT epoch, price, bid, ask, received_at FROM ticks WHERE market = ? ORDER BY epoch DESC LIMIT ?`,
		market, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ticks []types.Tick
	for rows.Next() {
		var (
			epoch      int64
			price      float64
			bid, ask   float64
			receivedAt int64
		)
		if err := rows.Scan(&epoch, &price, &bid, &ask, &receivedAt); err != nil {
			return nil, err
		}
		ticks = append(ticks, types.Tick{
			Market:     market,
			Price:      price,
			Bid:        bid,
			Ask:        ask,
			Timestamp:  time.Unix(epoch, 0).UTC(),
			Epoch:      epoch,
			ReceivedAt: receivedAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Reverse to chronological order.
	for i, j := 0, len(ticks)-1; i < j; i, j = i+1, j-1 {
		ticks[i], ticks[j] = ticks[j], ticks[i]
	}
	return ticks, nil
}

// CountTicks returns the number of persisted ticks for a market.
func (d *DB) CountTicks(market string) (int64, error) {
	var n int64
	err := d.sql.QueryRow(`SELECT COUNT(*) FROM ticks WHERE market = ?`, market).Scan(&n)
	return n, err
}

// UpsertCandles persists aggregated candles (INSERT ... ON CONFLICT UPDATE).
func (d *DB) UpsertCandles(market string, periodSeconds int, candles []types.Candle) error {
	if len(candles) == 0 {
		return nil
	}
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck

	stmt, err := tx.Prepare(`
		INSERT INTO candles (market, period_seconds, open_time, open, high, low, close, volume)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(market, period_seconds, open_time) DO UPDATE SET
			open = excluded.open, high = excluded.high, low = excluded.low,
			close = excluded.close, volume = excluded.volume`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, c := range candles {
		if _, err := stmt.Exec(market, periodSeconds, c.Timestamp.Unix(), c.Open, c.High, c.Low, c.Close, c.Volume); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// LoadCandles returns persisted candles for a market/period at or after
// sinceEpoch, in chronological order.
func (d *DB) LoadCandles(market string, periodSeconds int, sinceEpoch int64) ([]types.Candle, error) {
	rows, err := d.sql.Query(
		`SELECT open_time, open, high, low, close, volume FROM candles
		 WHERE market = ? AND period_seconds = ? AND open_time >= ?
		 ORDER BY open_time ASC`,
		market, periodSeconds, sinceEpoch,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var candles []types.Candle
	for rows.Next() {
		var (
			openTime        int64
			open, high, low float64
			closeP, volume  float64
		)
		if err := rows.Scan(&openTime, &open, &high, &low, &closeP, &volume); err != nil {
			return nil, err
		}
		candles = append(candles, types.Candle{
			Market:    market,
			Open:      open,
			High:      high,
			Low:       low,
			Close:     closeP,
			Volume:    volume,
			Timestamp: time.Unix(openTime, 0).UTC(),
		})
	}
	return candles, rows.Err()
}

// SavePending upserts an open pending prediction.
func (d *DB) SavePending(p *types.PendingPrediction) error {
	_, err := d.sql.Exec(`
		INSERT INTO pending_predictions
			(id, market, market_type, duration, direction, confidence, signal_epoch,
			 entry_epoch, entry_price, entry_bid, entry_ask, expiry_epoch,
			 payout_rate, payout_source, status, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'open', ?)
		ON CONFLICT(id) DO UPDATE SET
			entry_epoch = excluded.entry_epoch, entry_price = excluded.entry_price,
			entry_bid = excluded.entry_bid, entry_ask = excluded.entry_ask`,
		p.ID, p.Market, p.MarketType, p.Duration, p.Direction, p.Confidence, p.SignalEpoch,
		p.EntryEpoch, p.EntryPrice, p.EntryBid, p.EntryAsk, p.ExpiryEpoch,
		p.PayoutRate, p.PayoutSource, time.Now().Unix(),
	)
	return err
}

// DeletePending removes a pending prediction by id.
func (d *DB) DeletePending(id string) error {
	_, err := d.sql.Exec(`DELETE FROM pending_predictions WHERE id = ?`, id)
	return err
}

// LoadOpenPendings returns all pending predictions still marked open.
func (d *DB) LoadOpenPendings() ([]types.PendingPrediction, error) {
	rows, err := d.sql.Query(`
		SELECT id, market, market_type, duration, direction, confidence, signal_epoch,
		       entry_epoch, entry_price, entry_bid, entry_ask, expiry_epoch,
		       payout_rate, payout_source
		FROM pending_predictions WHERE status = 'open'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var pendings []types.PendingPrediction
	for rows.Next() {
		var p types.PendingPrediction
		if err := rows.Scan(&p.ID, &p.Market, &p.MarketType, &p.Duration, &p.Direction,
			&p.Confidence, &p.SignalEpoch, &p.EntryEpoch, &p.EntryPrice, &p.EntryBid,
			&p.EntryAsk, &p.ExpiryEpoch, &p.PayoutRate, &p.PayoutSource); err != nil {
			return nil, err
		}
		p.EntryTime = time.Unix(p.EntryEpoch, 0).UTC()
		pendings = append(pendings, p)
	}
	return pendings, rows.Err()
}

// SaveResult persists a closed trade result.
func (d *DB) SaveResult(r types.TradeResult) error {
	spread := 0
	if r.SpreadUsed {
		spread = 1
	}
	won := 0
	if r.Won {
		won = 1
	}
	_, err := d.sql.Exec(`
		INSERT OR REPLACE INTO trade_results
			(prediction_id, market, market_type, direction, entry_price, exit_price,
			 entry_epoch, exit_epoch, entry_bid, entry_ask, exit_bid, exit_ask,
			 spread_used, payout_rate, payout_source, duration, confidence, won,
			 profit_loss, price_change, closed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.PredictionID, r.Market, r.MarketType, r.Direction, r.EntryPrice, r.ExitPrice,
		r.EntryEpoch, r.ExitEpoch, r.EntryBid, r.EntryAsk, r.ExitBid, r.ExitAsk,
		spread, r.PayoutRate, r.PayoutSource, r.Duration, r.Confidence, won,
		r.ProfitLoss, r.PriceChange, time.Now().Unix(),
	)
	return err
}

// LoadAllResults returns every persisted trade result at or after sinceEpoch,
// grouped by market in chronological order (for stats rebuild on startup).
func (d *DB) LoadAllResults(sinceEpoch int64) (map[string][]types.TradeResult, error) {
	rows, err := d.sql.Query(`
		SELECT prediction_id, market, market_type, direction, entry_price, exit_price,
		       entry_epoch, exit_epoch, entry_bid, entry_ask, exit_bid, exit_ask,
		       spread_used, payout_rate, payout_source, duration, confidence, won,
		       profit_loss, price_change, closed_at
		FROM trade_results WHERE closed_at >= ? ORDER BY closed_at ASC`, sinceEpoch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string][]types.TradeResult)
	for rows.Next() {
		var (
			r           types.TradeResult
			spread, won int
			closedAt    int64
		)
		err := rows.Scan(&r.PredictionID, &r.Market, &r.MarketType, &r.Direction,
			&r.EntryPrice, &r.ExitPrice, &r.EntryEpoch, &r.ExitEpoch,
			&r.EntryBid, &r.EntryAsk, &r.ExitBid, &r.ExitAsk,
			&spread, &r.PayoutRate, &r.PayoutSource, &r.Duration, &r.Confidence,
			&won, &r.ProfitLoss, &r.PriceChange, &closedAt)
		if err != nil {
			return nil, err
		}
		r.SpreadUsed = spread == 1
		r.Won = won == 1
		r.EntryTime = time.Unix(r.EntryEpoch, 0).UTC()
		r.ExitTime = time.Unix(r.ExitEpoch, 0).UTC()
		out[r.Market] = append(out[r.Market], r)
	}
	return out, rows.Err()
}

// Prune deletes data older than the given UTC epoch cutoffs and returns the
// number of deleted rows.
func (d *DB) Prune(ticksBefore, candlesBefore, resultsBefore int64) (int64, int64, int64, error) {
	var deletedTicks, deletedCandles, deletedResults int64

	if ticksBefore > 0 {
		res, err := d.sql.Exec(`DELETE FROM ticks WHERE epoch < ?`, ticksBefore)
		if err != nil {
			return 0, 0, 0, fmt.Errorf("prune ticks: %w", err)
		}
		if deletedTicks, err = res.RowsAffected(); err != nil {
			return 0, 0, 0, err
		}
	}
	if candlesBefore > 0 {
		res, err := d.sql.Exec(`DELETE FROM candles WHERE open_time < ?`, candlesBefore)
		if err != nil {
			return 0, 0, 0, fmt.Errorf("prune candles: %w", err)
		}
		if deletedCandles, err = res.RowsAffected(); err != nil {
			return 0, 0, 0, err
		}
	}
	if resultsBefore > 0 {
		res, err := d.sql.Exec(`DELETE FROM trade_results WHERE closed_at < ?`, resultsBefore)
		if err != nil {
			return 0, 0, 0, fmt.Errorf("prune results: %w", err)
		}
		if deletedResults, err = res.RowsAffected(); err != nil {
			return 0, 0, 0, err
		}
	}
	return deletedTicks, deletedCandles, deletedResults, nil
}

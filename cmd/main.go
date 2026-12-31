package main

import (
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"otc-predictor/internal/api"
	"otc-predictor/internal/candles"
	"otc-predictor/internal/collector"
	"otc-predictor/internal/config"
	"otc-predictor/internal/logging"
	"otc-predictor/internal/payout"
	"otc-predictor/internal/persistence"
	"otc-predictor/internal/predictor"
	"otc-predictor/internal/signals"
	"otc-predictor/internal/storage"
	"otc-predictor/internal/tracker"
	"otc-predictor/pkg/types"
)

func main() {
	log.Println("🚀 OTC Predictor Starting...")

	// Load configuration
	cfg, err := config.Load("config.yaml")
	if err != nil {
		log.Fatalf("❌ Failed to load config: %v", err)
	}

	log.Printf("✅ Configuration loaded: %d markets configured", len(cfg.Markets))

	// Configure logging (rotating file + console)
	if logCloser, err := logging.Setup(cfg.Logging); err == nil && logCloser != nil {
		defer logCloser.Close()
	}

	// Initialize in-memory storage
	store := storage.NewMemoryStorage(cfg.Storage.MaxTicksInMemory)
	log.Println("✅ Storage initialized")

	// Optional SQLite persistence + startup warm-up
	var db *persistence.DB
	if cfg.Storage.PersistEnabled {
		db, err = persistence.Open(cfg.Storage.DBPath)
		if err != nil {
			log.Fatalf("❌ Failed to open persistence DB: %v", err)
		}
		defer db.Stop()

		warmStart := time.Now()
		restored := 0
		for _, market := range cfg.Markets {
			ticks, err := db.LoadRecentTicks(market, cfg.Storage.MaxTicksInMemory)
			if err != nil {
				log.Printf("⚠️ persistence: could not restore %s: %v", market, err)
				continue
			}
			if len(ticks) > 0 {
				store.LoadMarketTicks(market, ticks)
				restored += len(ticks)
			}
		}
		log.Printf("💾 Persistence ready (%s): restored %d ticks in %v",
			cfg.Storage.DBPath, restored, time.Since(warmStart).Round(time.Millisecond))
	}

	// Real payout provider (Deriv proposal over WebSocket, configured fallback)
	pay := payout.NewProvider(cfg.Backtest, cfg.DataSource.APIURL)

	// Result tracker (event-driven, tick-based resolution)
	resultTracker := tracker.NewResultTracker(store, cfg.Backtest, db, pay)
	log.Println("✅ Result tracker initialized")

	// Restore persisted results and pending trades, then rebuild stats
	if db != nil {
		since := time.Now().Add(-time.Duration(cfg.Storage.PersistResultsDays) * 24 * time.Hour).Unix()
		if results, err := db.LoadAllResults(since); err == nil {
			for market, marketResults := range results {
				store.LoadResults(market, marketResults)
			}
			resultTracker.CalculateAllStats()
		} else {
			log.Printf("⚠️ persistence: could not load results: %v", err)
		}

		if pendings, err := db.LoadOpenPendings(); err == nil && len(pendings) > 0 {
			resultTracker.RestorePendings(pendings)
			resultTracker.ResolveExpiredOnStartup()
			log.Printf("🔄 Restored %d pending predictions", len(pendings))
		} else if err != nil {
			log.Printf("⚠️ persistence: could not load pendings: %v", err)
		}
	}

	// Initialize prediction engine
	engine := predictor.NewEngine(store, cfg, resultTracker, pay)
	log.Println("✅ Prediction engine initialized")

	// Initialize OTC collector
	otcCollector := collector.NewOTCCollector(store, cfg.DataSource, cfg.Markets)
	otcCollector.SetTickConsumer(resultTracker)
	otcCollector.SetPersistence(db)
	if err := otcCollector.Start(); err != nil {
		log.Fatalf("❌ Failed to start OTC collector: %v", err)
	}

	// Start background tasks
	go startBackgroundTasks(engine, store, resultTracker, cfg, db)

	// Initialize and start API server
	server := api.NewServer(engine, store, resultTracker, cfg.API)
	server.SetPersistence(db)

	// 🚨 Boom & Crash entry-signal agent (read-only advisor; never executes)
	sigEnabled := cfg.Signals.Enabled
	sigStop := make(chan struct{})
	if sigEnabled {
		sigEngine := signals.NewEngine(store, db, cfg.Signals, cfg.Strategy, cfg.Markets)
		server.SetSignalEngine(sigEngine)
		go sigEngine.Run(sigStop)
	}

	go func() {
		if err := server.Start(); err != nil {
			log.Fatalf("❌ Failed to start API server: %v", err)
		}
	}()

	// Print usage instructions
	printUsageInstructions(cfg)

	// Wait for interrupt signal
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	log.Println("✅ System ready! Press Ctrl+C to stop")
	<-quit

	log.Println("\n🛑 Shutting down gracefully...")

	// Stop the signal agent first
	if sigEnabled {
		close(sigStop)
	}

	// Stop collector first so no new ticks arrive
	otcCollector.Stop()

	// Shutdown API server
	if err := server.Shutdown(); err != nil {
		log.Printf("⚠️  Error during shutdown: %v", err)
	}

	// Flush and close the database last
	if db != nil {
		db.Stop()
	}

	// Print final performance summary
	log.Println("\n" + resultTracker.GetPerformanceSummary())

	log.Println("👋 Goodbye!")
}

// startBackgroundTasks starts background maintenance tasks
func startBackgroundTasks(engine *predictor.Engine, store *storage.MemoryStorage, tracker *tracker.ResultTracker, cfg types.Config, db *persistence.DB) {
	// Cache cleanup every 30 seconds
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()

		for range ticker.C {
			engine.CleanupCache()
		}
	}()

	// Stats calculation every minute
	go func() {
		ticker := time.NewTicker(time.Duration(cfg.Tracking.CalculateStatsInterval) * time.Second)
		defer ticker.Stop()

		for range ticker.C {
			tracker.CalculateAllStats()
		}
	}()

	// Storage cleanup every hour
	go func() {
		ticker := time.NewTicker(time.Duration(cfg.Storage.AutoCleanupInterval) * time.Second)
		defer ticker.Stop()

		for range ticker.C {
			store.Cleanup(cfg.Storage.KeepPredictionsHours)
		}
	}()

	// Candle materialization + DB retention every hour
	if db != nil {
		go func() {
			ticker := time.NewTicker(1 * time.Hour)
			defer ticker.Stop()

			for range ticker.C {
				materializeCandles(store, db, cfg.Markets)

				now := time.Now().Unix()
				ticksBefore := now - int64(cfg.Storage.PersistTicksHours)*3600
				candlesBefore := now - int64(cfg.Storage.PersistCandlesDays)*86400
				resultsBefore := now - int64(cfg.Storage.PersistResultsDays)*86400

				dt, dc, dr, err := db.Prune(ticksBefore, candlesBefore, resultsBefore)
				if err != nil {
					log.Printf("⚠️ retention prune failed: %v", err)
				} else if dt+dc+dr > 0 {
					log.Printf("🧹 retention: pruned %d ticks, %d candles, %d results", dt, dc, dr)
				}
			}
		}()
	}

	// Performance summary every 5 minutes
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()

		for range ticker.C {
			summary := tracker.GetPerformanceSummary()
			log.Println(summary)
		}
	}()
}

// materializeCandles persists aggregated candles for every market so long-term
// history survives the short raw-tick retention window.
func materializeCandles(store *storage.MemoryStorage, db *persistence.DB, markets []string) {
	for _, market := range markets {
		ticks := store.GetTicks(market, 20000)
		if len(ticks) == 0 {
			continue
		}

		var periods []time.Duration
		if predictor.GetMarketType(market) == "forex" {
			periods = []time.Duration{1 * time.Minute, 2 * time.Minute, 5 * time.Minute}
		} else {
			periods = []time.Duration{5 * time.Second, 10 * time.Second, 30 * time.Second}
		}

		for _, period := range periods {
			candleData := candles.TicksToCandles(ticks, period)
			if len(candleData) == 0 {
				continue
			}
			// Persist only the most recent candles; older ones are already stored.
			if len(candleData) > 240 {
				candleData = candleData[len(candleData)-240:]
			}
			if err := db.UpsertCandles(market, int(period.Seconds()), candleData); err != nil {
				log.Printf("⚠️ candle materialization failed for %s (%v): %v", market, period, err)
			}
		}
	}
	log.Println("💾 Candle materialization completed")
}

// printUsageInstructions prints API usage instructions
func printUsageInstructions(cfg types.Config) {
	log.Println("\n" + strings.Repeat("=", 70))
	log.Println("📚 API USAGE INSTRUCTIONS")
	log.Println(strings.Repeat("=", 70))
	log.Printf("\n🌐 Dashboard: http://localhost:%d\n", cfg.API.Port)
	log.Printf("\n📡 ENDPOINTS:\n")
	log.Printf("  GET  /live                               - Liveness probe\n")
	log.Printf("  GET  /ready                              - Readiness probe\n")
	log.Printf("  GET  /api/health                         - Health check\n")
	log.Printf("  GET  /api/metrics                        - Operational metrics\n")
	log.Printf("  GET  /api/markets                        - List active markets\n")
	log.Printf("  GET  /api/predict/:market/:duration      - Get prediction\n")
	log.Printf("  GET  /api/predict/all/:duration          - All market predictions\n")
	log.Printf("  GET  /api/indicators/:market/:duration   - Indicator history\n")
	log.Printf("  GET  /api/backtest/:market/:duration     - Historical backtest (?walkforward=N)\n")
	log.Printf("  GET  /api/stats                          - All statistics\n")
	log.Printf("  GET  /api/stats/:market                  - Market statistics\n")
	log.Printf("  GET  /api/results/:market                - Trade results\n")
	log.Printf("  GET  /api/performance                    - Performance summary\n")
	log.Printf("  WS   /api/stream/:market?duration=60     - Real-time predictions\n")
	log.Printf("\n💡 EXAMPLES:\n")
	log.Printf("  curl http://localhost:%d/api/predict/volatility_75_1s/60\n", cfg.API.Port)
	log.Printf("  curl http://localhost:%d/api/stats/volatility_75_1s\n", cfg.API.Port)
	log.Printf("  curl http://localhost:%d/api/markets\n", cfg.API.Port)
	log.Println("\n" + strings.Repeat("=", 70) + "\n")
}

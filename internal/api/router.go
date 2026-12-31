package api

import (
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"otc-predictor/internal/persistence"
	"otc-predictor/internal/predictor"
	"otc-predictor/internal/signals"
	"otc-predictor/internal/storage"
	"otc-predictor/internal/tracker"
	"otc-predictor/pkg/types"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/cors"
	"github.com/gofiber/fiber/v2/middleware/logger"
	"github.com/gofiber/websocket/v2"
)

// Server represents the API server
type Server struct {
	app     *fiber.App
	handler *Handler
	config  types.APIConfig
}

// NewServer creates a new API server
func NewServer(
	engine *predictor.Engine,
	storage *storage.MemoryStorage,
	tracker *tracker.ResultTracker,
	config types.APIConfig,
) *Server {
	app := fiber.New(fiber.Config{
		AppName: "OTC Predictor API",
		// Hardening: bound every request so a slow client or a heavy endpoint
		// cannot hold connections indefinitely.
		ReadTimeout:    15 * time.Second,
		WriteTimeout:   120 * time.Second, // backtests can be CPU-heavy
		IdleTimeout:    60 * time.Second,
		ReadBufferSize: 4096,
	})

	// Middleware
	if config.EnableCORS {
		app.Use(cors.New(cors.Config{
			AllowOrigins: "*",
			AllowMethods: "GET,POST,PUT,DELETE,OPTIONS",
			AllowHeaders: "Origin, Content-Type, Accept",
		}))
	}

	app.Use(rateLimitMiddleware())

	app.Use(logger.New(logger.Config{
		Format: "[${time}] ${status} - ${method} ${path} (${latency})\n",
	}))

	handler := NewHandler(engine, storage, tracker)

	return &Server{
		app:     app,
		handler: handler,
		config:  config,
	}
}

// SetPersistence attaches the persistence layer to the handlers (optional).
func (s *Server) SetPersistence(db *persistence.DB) { s.handler.SetDB(db) }

// SetSignalEngine attaches the Boom & Crash signal agent to the handlers (optional).
func (s *Server) SetSignalEngine(se *signals.Engine) { s.handler.SetSignalEngine(se) }

// rateLimitMiddleware applies a simple per-IP fixed-window rate limit to API
// requests. The dashboard polls a handful of endpoints; 300 req/min per IP is
// generous for a single user and blocks runaway clients.
func rateLimitMiddleware() fiber.Handler {
	const limit = 300
	const window = time.Minute

	var (
		mu      sync.Mutex
		buckets = make(map[string]*rateBucket)
	)

	return func(c *fiber.Ctx) error {
		if !strings.HasPrefix(c.Path(), "/api/") {
			return c.Next()
		}

		ip := c.IP()
		now := time.Now()

		mu.Lock()
		b, ok := buckets[ip]
		if !ok || now.Sub(b.windowStart) > window {
			b = &rateBucket{windowStart: now, count: 0}
			buckets[ip] = b
		}
		b.count++
		count := b.count
		mu.Unlock()

		if count > limit {
			return c.Status(429).JSON(fiber.Map{"error": "rate limit exceeded"})
		}
		return c.Next()
	}
}

type rateBucket struct {
	windowStart time.Time
	count       int
}

// SetupRoutes configures all API routes
func (s *Server) SetupRoutes() {
	// API routes
	api := s.app.Group("/api")

	// Health check
	api.Get("/health", s.handler.Health)

	// Markets
	api.Get("/markets", s.handler.GetMarkets)

	// ⭐ NEW: Best trading opportunities
	api.Get("/best-markets", s.handler.GetBestMarkets)

	// Predictions
	// NOTE: the static /predict/all/:duration route must be registered before
	// /predict/:market/:duration, otherwise "all" is captured as a market name.
	api.Get("/predict/all/:duration", s.handler.GetAllPredictions)
	api.Get("/predict/:market/:duration", s.handler.GetPrediction)

	// Indicator history & historical backtest
	api.Get("/indicators/:market/:duration", s.handler.GetIndicatorHistory)
	api.Get("/backtest/:market/:duration", s.handler.RunBacktest)

	// Full-history directional drift analysis (read-only)
	api.Get("/drift/:market/:duration", s.handler.GetDrift)

	// Duration optimization (read-only)
	api.Get("/optimize/:market", s.handler.GetOptimizeDuration)

	// Final trade recommendation (decision-support, read-only)
	api.Get("/decision/:market/:duration", s.handler.GetDecision)

	// 🚨 Boom & Crash entry-signal agent (read-only): live signals + history
	api.Get("/signals", s.handler.GetSignals)
	api.Get("/signals/history", s.handler.GetSignalHistory)

	// Operational metrics
	api.Get("/metrics", s.handler.Metrics)

	// Statistics
	api.Get("/stats", s.handler.GetAllStats)
	api.Get("/stats/:market", s.handler.GetStats)

	// Results
	api.Get("/results/:market", s.handler.GetResults)
	api.Get("/performance", s.handler.GetPerformanceSummary)

	// WebSocket for real-time predictions
	if s.config.WebSocketEnabled {
		api.Get("/stream/:market", websocket.New(s.handler.WebSocketHandler))
	}

	// Operational probes (outside /api so monitoring can hit them directly)
	s.app.Get("/live", s.handler.Live)
	s.app.Get("/ready", s.handler.Ready)

	// Serve dashboard at root
	s.app.Get("/", func(c *fiber.Ctx) error {
		return c.SendFile("./web/dashboard.html")
	})

	// Serve favicon (prevent 404)
	s.app.Get("/favicon.ico", func(c *fiber.Ctx) error {
		// Check if favicon exists, otherwise return 204 No Content
		if _, err := os.Stat("./web/favicon.ico"); err == nil {
			return c.SendFile("./web/favicon.ico")
		}
		return c.SendStatus(204)
	})

	// Serve other static files if needed
	s.app.Static("/static", "./web/static")

	// 404 handler for everything else
	s.app.Use(func(c *fiber.Ctx) error {
		return c.Status(404).JSON(fiber.Map{
			"error": "Not found",
			"path":  c.Path(),
		})
	})
}

// Start starts the API server
func (s *Server) Start() error {
	s.SetupRoutes()

	addr := fmt.Sprintf("%s:%d", s.config.Host, s.config.Port)
	log.Printf("🌐 API Server starting on http://%s", addr)
	log.Printf("📊 Dashboard: http://%s", addr)
	log.Printf("🎯 Best Markets API: http://%s/api/best-markets", addr)
	log.Printf("📡 WebSocket: ws://%s/api/stream/:market", addr)

	return s.app.Listen(addr)
}

// Shutdown gracefully shuts down the server
func (s *Server) Shutdown() error {
	return s.app.Shutdown()
}

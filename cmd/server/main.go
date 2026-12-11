package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/al17091/adytum_fama/pkg/csp"
	"github.com/al17091/adytum_fama/pkg/storage"
	"github.com/al17091/adytum_fama/web"
)

func getEnv(key, defaultVal string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return defaultVal
}

type Server struct {
	dbMu      sync.RWMutex
	db        *storage.DB
	staticFS  fs.FS
	staticDir string
	cspEngine *csp.Engine
	// pingDB overrides the DB ping used by /readyz (nil = db.Ping); for tests.
	pingDB func(ctx context.Context, db *storage.DB) error
}

func (s *Server) getDB() *storage.DB {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	return s.db
}

func (s *Server) setDB(db *storage.DB) {
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	s.db = db
}

func (s *Server) closeDB() {
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	if s.db != nil {
		s.db.Close()
		s.db = nil
	}
}

func (s *Server) reconnectLoop(ctx context.Context, pgDSN string) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if s.getDB() != nil {
				return
			}
			connectCtx, connectCancel := context.WithTimeout(ctx, 5*time.Second)
			db, err := storage.NewDB(connectCtx, pgDSN)
			connectCancel()
			if err != nil {
				log.Printf("[WARN] Background reconnect to PostgreSQL failed: %v", err)
				continue
			}
			log.Println("[INFO] Successfully established PostgreSQL connection in background loop.")
			s.setDB(db)
			return
		}
	}
}

func main() {
	port := getEnv("PORT", "8080")
	pgDSN := getEnv("POSTGRES_DSN", "postgres://adytum:adytum@localhost:5432/adytum_fama?sslmode=disable")
	staticDir := getEnv("STATIC_DIR", "")

	log.Printf("[INFO] Initializing AdytumFama Web & API Server on port %s...", port)

	// Connect to database with initial retries (e.g. during pod co-scheduling)
	var db *storage.DB
	var err error
	if pgDSN != "" {
		maxRetries := 10
		retryInterval := 2 * time.Second
		for i := 1; i <= maxRetries; i++ {
			connectCtx, connectCancel := context.WithTimeout(context.Background(), 5*time.Second)
			db, err = storage.NewDB(connectCtx, pgDSN)
			connectCancel()
			if err == nil {
				log.Println("[INFO] Successfully connected to PostgreSQL.")
				break
			}
			log.Printf("[WARN] PostgreSQL connection attempt %d/%d failed: %v", i, maxRetries, err)
			if i < maxRetries {
				time.Sleep(retryInterval)
			}
		}
		if err != nil {
			log.Printf("[WARN] Initial PostgreSQL connection failed after %d attempts (%v). Running in degraded mode with background reconnect.", maxRetries, err)
		}
	}

	// Prepare embedded static filesystem
	subFS, err := fs.Sub(web.StaticAssets, "out")
	if err != nil {
		log.Fatalf("[FATAL] Failed resolving embedded static assets: %v", err)
	}

	cspEngine, err := csp.NewEngine(subFS, staticDir)
	if err != nil {
		log.Fatalf("[FATAL] Failed initializing CSP v3 engine: %v", err)
	}

	srv := &Server{
		db:        db,
		staticFS:  subFS,
		staticDir: staticDir,
		cspEngine: cspEngine,
	}

	// Background context for server lifecycle (reconnect loop, etc.)
	serverCtx, serverCancel := context.WithCancel(context.Background())
	defer serverCancel()

	if pgDSN != "" && db == nil {
		go srv.reconnectLoop(serverCtx, pgDSN)
	}

	mux := http.NewServeMux()

	// Health check endpoints
	mux.HandleFunc("/healthz", srv.handleHealthz)
	mux.HandleFunc("/guardinfo/api/healthz", srv.handleHealthz)
	mux.HandleFunc("/readyz", srv.handleReadyz)
	mux.HandleFunc("/guardinfo/api/readyz", srv.handleReadyz)

	// Pre-aggregated snapshot API (1-3ms response)
	mux.HandleFunc("/guardinfo/api/snapshot", srv.handleSnapshot)

	// Historical events query & log explorer API
	mux.HandleFunc("/guardinfo/api/events", srv.handleQueryEvents)

	// Redirect root to /guardinfo/
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/guardinfo/", http.StatusMovedPermanently)
			return
		}
		srv.handleStatic(w, r)
	})

	httpServer := &http.Server{
		Addr:         ":" + port,
		Handler:      withSecurityHeaders(mux),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	// Graceful shutdown handling
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	go func() {
		log.Printf("[INFO] Server listening on http://0.0.0.0:%s/guardinfo", port)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("[FATAL] HTTP server error: %v", err)
		}
	}()

	<-stop
	log.Println("[INFO] Shutting down server gracefully...")
	serverCancel()

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()

	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		log.Printf("[ERROR] Server shutdown failed: %v", err)
	}
	srv.closeDB()
	log.Println("[INFO] Server stopped.")
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

// handleReadyz reports readiness: 200 only when the DB is connected and pingable.
// Liveness (/healthz) intentionally stays DB-independent so the pod is not
// kill-looped while reconnectLoop recovers connectivity.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	db := s.getDB()
	if db == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"status":"unavailable"}`))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	ping := db.Ping
	if s.pingDB != nil {
		ping = func(ctx context.Context) error { return s.pingDB(ctx, db) }
	}
	if err := ping(ctx); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"status":"unavailable"}`))
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

func (s *Server) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	window := r.URL.Query().Get("window")
	if window != "7d" {
		window = "24h"
	}

	db := s.getDB()
	if db == nil {
		http.Error(w, `{"error":"database unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	payload, err := db.GetSnapshot(r.Context(), window)
	if err != nil {
		log.Printf("[INFO] Snapshot cache miss for window %s, generating on-the-fly: %v", window, err)
		payload, err = db.BuildSnapshot(r.Context(), window)
		if err != nil {
			log.Printf("[WARN] Snapshot query failed for window %s: %v", window, err)
			http.Error(w, `{"error":"snapshot not ready"}`, http.StatusNotFound)
			return
		}
		// Async save to cache
		go func() {
			_ = db.SaveSnapshot(context.Background(), window, *payload)
		}()
	}

	// CloudFront edge cache policy: 5 min browser, 30 min CloudFront edge, 60 min stale
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300, s-maxage=1800, stale-while-revalidate=3600")

	if err := json.NewEncoder(w).Encode(payload); err != nil {
		log.Printf("[ERROR] Failed encoding snapshot response: %v", err)
	}
}

func (s *Server) handleQueryEvents(w http.ResponseWriter, r *http.Request) {
	db := s.getDB()
	if db == nil {
		http.Error(w, `{"error":"database unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	window := r.URL.Query().Get("window")
	duration := 24 * time.Hour
	if window == "7d" {
		duration = 7 * 24 * time.Hour
	} else if window == "3d" {
		duration = 3 * 24 * time.Hour
	}

	limit := 100
	if lStr := r.URL.Query().Get("limit"); lStr != "" {
		if l, err := strconv.Atoi(lStr); err == nil && l > 0 {
			limit = l
		}
	}

	offset := 0
	if oStr := r.URL.Query().Get("offset"); oStr != "" {
		if o, err := strconv.Atoi(oStr); err == nil && o >= 0 {
			offset = o
		}
	}

	filter := storage.EventFilter{
		Since:          time.Now().UTC().Add(-duration),
		Layer:          r.URL.Query().Get("layer"),
		Classification: r.URL.Query().Get("classification"),
		Search:         r.URL.Query().Get("q"),
		Limit:          limit,
		Offset:         offset,
	}

	result, err := db.QueryBlockEvents(r.Context(), filter)
	if err != nil {
		log.Printf("[ERROR] QueryBlockEvents failed: %v", err)
		http.Error(w, `{"error":"failed querying events"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=15, stale-while-revalidate=30")
	if err := json.NewEncoder(w).Encode(result); err != nil {
		log.Printf("[ERROR] Failed encoding events response: %v", err)
	}
}

func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Permissions-Policy", "accelerometer=(), camera=(), geolocation=(), gyroscope=(), magnetometer=(), microphone=(), payment=(), usb=()")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Content-Security-Policy", csp.StrictAPICSP())
		next.ServeHTTP(w, r)
	})
}

func (s *Server) serveHTMLBytes(w http.ResponseWriter, r *http.Request, rawHTML []byte, statusCode int) {
	transformed, cspHeader, err := s.cspEngine.TransformHTML(rawHTML)
	if err != nil {
		log.Printf("[ERROR] Failed transforming HTML for CSP v3: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Security-Policy", cspHeader)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// Dynamic per-request cryptographic nonces require fresh HTML responses
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.WriteHeader(statusCode)
	if r.Method != http.MethodHead {
		_, _ = w.Write(transformed)
	}
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	// Trim prefix "/guardinfo"
	relPath := strings.TrimPrefix(r.URL.Path, "/guardinfo")
	relPath = strings.TrimPrefix(relPath, "/")
	if relPath == "" {
		relPath = "index.html"
	}

	// If asset is inside _next/static, apply immutable long-term caching
	if strings.HasPrefix(relPath, "_next/static/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}

	// Try multiple candidate file paths for clean URLs (e.g. "events" -> "events/index.html", "events.html")
	candidates := []string{relPath}
	if !strings.Contains(path.Base(relPath), ".") {
		candidates = []string{
			path.Join(relPath, "index.html"),
			relPath + ".html",
			relPath,
		}
	}

	// Serve from custom local directory if provided
	if s.staticDir != "" {
		for _, c := range candidates {
			filePath := path.Join(s.staticDir, c)
			if info, err := os.Stat(filePath); err == nil && !info.IsDir() {
				if strings.HasSuffix(c, ".html") {
					if data, readErr := os.ReadFile(filePath); readErr == nil {
						s.serveHTMLBytes(w, r, data, http.StatusOK)
						return
					}
				}
				http.ServeFile(w, r, filePath)
				return
			}
		}
		// Fallback to 404.html or index.html
		if data, err := os.ReadFile(path.Join(s.staticDir, "404.html")); err == nil {
			s.serveHTMLBytes(w, r, data, http.StatusNotFound)
			return
		}
		if data, err := os.ReadFile(path.Join(s.staticDir, "index.html")); err == nil {
			s.serveHTMLBytes(w, r, data, http.StatusOK)
			return
		}
		http.NotFound(w, r)
		return
	}

	// Check file existence in embedded FS
	for _, c := range candidates {
		f, err := s.staticFS.Open(c)
		if err == nil {
			stat, statErr := f.Stat()
			if statErr == nil && !stat.IsDir() {
				defer f.Close()
				if strings.HasSuffix(c, ".html") {
					data, readErr := io.ReadAll(f)
					if readErr == nil {
						s.serveHTMLBytes(w, r, data, http.StatusOK)
						return
					}
				}
				if rs, ok := f.(io.ReadSeeker); ok {
					http.ServeContent(w, r, path.Base(c), time.Time{}, rs)
					return
				}
				data, readErr := io.ReadAll(f)
				if readErr == nil {
					_, _ = w.Write(data)
					return
				}
			}
			f.Close()
		}
	}

	// Fallback to 404.html if present, otherwise index.html
	if notFoundFile, nfErr := s.staticFS.Open("404.html"); nfErr == nil {
		defer notFoundFile.Close()
		if data, readErr := io.ReadAll(notFoundFile); readErr == nil {
			s.serveHTMLBytes(w, r, data, http.StatusNotFound)
			return
		}
	}

	indexFile, indexErr := s.staticFS.Open("index.html")
	if indexErr != nil {
		http.NotFound(w, r)
		return
	}
	defer indexFile.Close()
	data, _ := io.ReadAll(indexFile)
	s.serveHTMLBytes(w, r, data, http.StatusOK)
}

package server

import (
	"errors"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/victortrac/busygraph/internal/tracker"
	"github.com/victortrac/busygraph/internal/videocall"
)

// NewServer creates an HTTP server with /metrics, dashboard routes, timeouts,
// and DNS-rebinding Host header protection when bound to a loopback address.
func NewServer(addr string, t *tracker.Tracker, vc videocall.Detector) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	RegisterDashboard(mux, t, vc)

	return &http.Server{
		Addr:              addr,
		Handler:           hostValidationMiddleware(addr, mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}

// Start starts the metrics and dashboard server on the given address.
func Start(addr string, t *tracker.Tracker, vc videocall.Detector) {
	srv := NewServer(addr, t, vc)
	log.Printf("Starting metrics server on %s", addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("Error starting server: %v", err)
	}
}

// hostValidationMiddleware protects loopback-bound servers from DNS-rebinding
// attacks by rejecting requests whose Host header is not localhost, 127.0.0.1, or ::1.
func hostValidationMiddleware(addr string, next http.Handler) http.Handler {
	if !isLoopbackBindAddr(addr) {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isAllowedLoopbackHost(r.Host) {
			http.Error(w, "Forbidden: invalid Host header", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopbackBindAddr(addr string) bool {
	host := extractHost(addr)
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

func isAllowedLoopbackHost(hostHeader string) bool {
	switch extractHost(hostHeader) {
	case "localhost", "127.0.0.1", "::1":
		return true
	default:
		return false
	}
}

func extractHost(hostport string) string {
	if hostport == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return strings.ToLower(h)
	}
	if strings.HasPrefix(hostport, "[") && strings.HasSuffix(hostport, "]") {
		return strings.ToLower(hostport[1 : len(hostport)-1])
	}
	return strings.ToLower(hostport)
}

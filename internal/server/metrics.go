package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/brettinternet/worklease/internal/reason"
	"github.com/brettinternet/worklease/internal/store"
)

// NewLogger creates a structured slog logger for the hosted server.
// Supported formats are "text" (default when empty) and "json".
func NewLogger(w io.Writer, format string) (*slog.Logger, error) {
	normalized := normalizeLogFormat(format)
	switch normalized {
	case "", "text", "json":
	default:
		return nil, reason.New(reason.ReasonConfigInvalid, "logFormat must be text or json")
	}
	if w == nil {
		return slog.New(slog.DiscardHandler), nil
	}
	switch normalized {
	case "", "text":
		return slog.New(slog.NewTextHandler(w, nil)), nil
	default:
		return slog.New(slog.NewJSONHandler(w, nil)), nil
	}
}

func normalizeLogFormat(format string) string {
	return strings.ToLower(strings.TrimSpace(format))
}

// MetricsSnapshot is the structured operational telemetry view returned by
// POST /v1/admin/metrics and rendered on the optional Prometheus /metrics listener.
type MetricsSnapshot struct {
	RequestsTotal                 int64            `json:"requestsTotal"`
	RequestsByRoute               map[string]int64 `json:"requestsByRoute"`
	RequestsByStatus              map[string]int64 `json:"requestsByStatus"`
	ErrorsByReason                map[string]int64 `json:"errorsByReason"`
	RateLimitedTotal              int64            `json:"rateLimitedTotal"`
	ClaimAcquiresTotal            int64            `json:"claimAcquiresTotal"`
	ClaimContentionsTotal         int64            `json:"claimContentionsTotal"`
	ClaimReleasesTotal            int64            `json:"claimReleasesTotal"`
	ClaimRevocationsTotal         int64            `json:"claimRevocationsTotal"`
	ActiveClaims                  int64            `json:"activeClaims"`
	ActiveWatchers                int64            `json:"activeWatchers"`
	SQLiteDBBytes                 int64            `json:"sqliteDBBytes"`
	SQLiteWALBytes                int64            `json:"sqliteWALBytes"`
	TLSCertExpiryRemainingSeconds *float64         `json:"tlsCertExpiryRemainingSeconds,omitempty"`
}

type routeStatusKey struct {
	route  string
	status int
}

type serverMetrics struct {
	mu                    sync.Mutex
	requestsTotal         int64
	byRouteStatus         map[routeStatusKey]int64
	errorsByReason        map[string]int64
	rateLimitedTotal      int64
	claimAcquiresTotal    int64
	claimContentionsTotal int64
	claimReleasesTotal    int64
	claimRevocationsTotal int64
}

func newServerMetrics() *serverMetrics {
	return &serverMetrics{
		byRouteStatus:  map[routeStatusKey]int64{},
		errorsByReason: map[string]int64{},
	}
}

func (m *serverMetrics) recordRequest(route string, status int, reasonCode string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requestsTotal++
	m.byRouteStatus[routeStatusKey{route: route, status: status}]++
	if reasonCode != "" {
		m.errorsByReason[reasonCode]++
	}
	if status == http.StatusTooManyRequests || reasonCode == reason.ReasonRateLimited {
		m.rateLimitedTotal++
	}
	switch route {
	case "/v1/claims/acquire":
		if status == http.StatusOK {
			m.claimAcquiresTotal++
		} else if reasonCode == reason.ReasonAlreadyClaimed {
			m.claimContentionsTotal++
		}
	case "/v1/claims/release":
		if status == http.StatusOK {
			m.claimReleasesTotal++
		}
	case "/v1/admin/claims/revoke":
		if status == http.StatusOK {
			m.claimRevocationsTotal++
		}
	}
}

func (m *serverMetrics) copyCounters() (MetricsSnapshot, map[routeStatusKey]int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	byRoute := make(map[string]int64)
	byStatus := make(map[string]int64)
	byRouteStatus := make(map[routeStatusKey]int64, len(m.byRouteStatus))
	for key, count := range m.byRouteStatus {
		byRouteStatus[key] = count
		byRoute[key.route] += count
		byStatus[strconv.Itoa(key.status)] += count
	}
	errorsByReason := make(map[string]int64, len(m.errorsByReason))
	for code, count := range m.errorsByReason {
		errorsByReason[code] = count
	}
	return MetricsSnapshot{
		RequestsTotal:         m.requestsTotal,
		RequestsByRoute:       byRoute,
		RequestsByStatus:      byStatus,
		ErrorsByReason:        errorsByReason,
		RateLimitedTotal:      m.rateLimitedTotal,
		ClaimAcquiresTotal:    m.claimAcquiresTotal,
		ClaimContentionsTotal: m.claimContentionsTotal,
		ClaimReleasesTotal:    m.claimReleasesTotal,
		ClaimRevocationsTotal: m.claimRevocationsTotal,
	}, byRouteStatus
}

func (s *Server) metricsSnapshotWithRouteStatus(activeClaims int64) (MetricsSnapshot, map[routeStatusKey]int64) {
	snap, byRouteStatus := s.metrics.copyCounters()
	snap.ActiveClaims = activeClaims
	snap.ActiveWatchers = s.watches.activeCount()
	snap.SQLiteDBBytes = fileSizeOrZero(filepath.Join(s.cfg.Home, store.DatabaseFileName))
	snap.SQLiteWALBytes = fileSizeOrZero(filepath.Join(s.cfg.Home, store.DatabaseFileName+"-wal"))
	if notAfter, ok := s.tlsCertNotAfter(); ok {
		remaining := time.Until(notAfter).Seconds()
		snap.TLSCertExpiryRemainingSeconds = &remaining
	}
	return snap, byRouteStatus
}

func (s *Server) activeClaimsCount(ctx context.Context) (int64, error) {
	var count int64
	now := s.service.ResponseContext().AuthorityTime.UnixMicro()
	err := s.store.Read(ctx, func(tx *store.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT count(*) FROM claims WHERE expires_at>?`, now).Scan(&count)
	})
	return count, err
}

// MetricsHandler exposes the opt-in Prometheus text exposition endpoint on GET /metrics.
func (s *Server) MetricsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		activeClaims, err := s.activeClaimsCount(r.Context())
		if err != nil {
			http.Error(w, "metrics unavailable", http.StatusServiceUnavailable)
			return
		}
		snap, byRouteStatus := s.metricsSnapshotWithRouteStatus(activeClaims)
		body := formatPrometheusMetrics(snap, byRouteStatus)
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store, max-age=0")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body)
	})
}

func formatPrometheusMetrics(snap MetricsSnapshot, byRouteStatus map[routeStatusKey]int64) string {
	var b strings.Builder
	b.WriteString("# HELP worklease_http_requests_total Total HTTP requests handled by the hosted authority.\n")
	b.WriteString("# TYPE worklease_http_requests_total counter\n")
	keys := make([]routeStatusKey, 0, len(byRouteStatus))
	for k := range byRouteStatus {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].route != keys[j].route {
			return keys[i].route < keys[j].route
		}
		return keys[i].status < keys[j].status
	})
	for _, k := range keys {
		fmt.Fprintf(&b, "worklease_http_requests_total{route=%q,status=%q} %d\n", k.route, strconv.Itoa(k.status), byRouteStatus[k])
	}

	b.WriteString("# HELP worklease_http_errors_total Total HTTP error responses by structured reason code.\n")
	b.WriteString("# TYPE worklease_http_errors_total counter\n")
	reasons := make([]string, 0, len(snap.ErrorsByReason))
	for r := range snap.ErrorsByReason {
		reasons = append(reasons, r)
	}
	sort.Strings(reasons)
	for _, r := range reasons {
		fmt.Fprintf(&b, "worklease_http_errors_total{reason=%q} %d\n", r, snap.ErrorsByReason[r])
	}

	writePromInt(&b, "worklease_rate_limited_total", "counter", "Total requests rejected by rate or watch limits.", snap.RateLimitedTotal)
	writePromInt(&b, "worklease_claim_acquires_total", "counter", "Total successful remote claim acquires.", snap.ClaimAcquiresTotal)
	writePromInt(&b, "worklease_claim_contentions_total", "counter", "Total remote claim acquire contentions (already-claimed).", snap.ClaimContentionsTotal)
	writePromInt(&b, "worklease_claim_releases_total", "counter", "Total successful remote claim releases.", snap.ClaimReleasesTotal)
	writePromInt(&b, "worklease_claim_revocations_total", "counter", "Total successful admin claim revocations.", snap.ClaimRevocationsTotal)
	writePromInt(&b, "worklease_active_claims", "gauge", "Current number of active unexpired claims.", snap.ActiveClaims)
	writePromInt(&b, "worklease_active_watchers", "gauge", "Current number of active /v1/watch connections.", snap.ActiveWatchers)
	writePromInt(&b, "worklease_sqlite_db_bytes", "gauge", "Current SQLite database file size in bytes.", snap.SQLiteDBBytes)
	writePromInt(&b, "worklease_sqlite_wal_bytes", "gauge", "Current SQLite WAL file size in bytes.", snap.SQLiteWALBytes)
	if snap.TLSCertExpiryRemainingSeconds != nil {
		b.WriteString("# HELP worklease_tls_cert_expiry_remaining_seconds Seconds remaining until the TLS leaf certificate expires.\n")
		b.WriteString("# TYPE worklease_tls_cert_expiry_remaining_seconds gauge\n")
		fmt.Fprintf(&b, "worklease_tls_cert_expiry_remaining_seconds %.3f\n", *snap.TLSCertExpiryRemainingSeconds)
	}
	return b.String()
}

func writePromInt(b *strings.Builder, name, metricType, help string, value int64) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s %s\n%s %d\n", name, help, name, metricType, name, value)
}

func fileSizeOrZero(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

func (s *Server) setTLSCertNotAfter(notAfter time.Time) {
	s.tlsMu.Lock()
	s.tlsNotAfter = notAfter
	s.tlsMu.Unlock()
}

func (s *Server) tlsCertNotAfter() (time.Time, bool) {
	s.tlsMu.RLock()
	notAfter := s.tlsNotAfter
	s.tlsMu.RUnlock()
	return notAfter, !notAfter.IsZero()
}

func certNotAfterFromTLS(cert tls.Certificate) (time.Time, bool) {
	if cert.Leaf != nil {
		return cert.Leaf.NotAfter, true
	}
	if len(cert.Certificate) == 0 {
		return time.Time{}, false
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return time.Time{}, false
	}
	return leaf.NotAfter, true
}

func loadCertNotAfter(path string) (time.Time, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}, false
	}
	for len(data) > 0 {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		leaf, err := x509.ParseCertificate(block.Bytes)
		if err == nil {
			return leaf.NotAfter, true
		}
	}
	return time.Time{}, false
}

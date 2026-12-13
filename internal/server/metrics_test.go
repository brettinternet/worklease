package server

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/brettinternet/worklease/internal/lease"
	"github.com/brettinternet/worklease/internal/reason"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func writeSelfSignedCert(t *testing.T, dir string, notAfter time.Time) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "worklease-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPath := filepath.Join(dir, "server.crt")
	keyPath := filepath.Join(dir, "server.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

func TestNewLoggerValidatesFormatWithNilWriter(t *testing.T) {
	t.Parallel()
	for _, format := range []string{"", "text", "json"} {
		if _, err := NewLogger(nil, format); err != nil {
			t.Errorf("NewLogger(nil, %q): %v", format, err)
		}
	}
	if _, err := NewLogger(nil, "xml"); err == nil {
		t.Fatal("NewLogger(nil, \"xml\") unexpectedly accepted invalid format")
	}
}

func TestStructuredLoggingFormatsAndSecretRedaction(t *testing.T) {
	t.Parallel()
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			t.Parallel()
			cfg := testConfig()
			cfg.HealthRate = 1
			cfg.LogFormat = format
			srv, invite := newHostedTestServerWithConfig(t, cfg)
			logs := &lockedBuffer{}
			logger, err := NewLogger(logs, format)
			if err != nil {
				t.Fatalf("NewLogger(%q): %v", format, err)
			}
			srv.logger = logger

			ctx := srv.service.ResponseContext()
			common := map[string]any{
				"protocolVersion":   ProtocolVersion,
				"authorityId":       ctx.AuthorityID,
				"expectedRestoreId": ctx.RestoreID,
			}
			deadline := time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)
			installID := strings.Repeat("1", 32)
			installToken := strings.Repeat("a", 64)
			claimToken1 := strings.Repeat("b", 64)
			claimToken2 := strings.Repeat("c", 64)

			// Enroll with invite + installation bearer secret.
			enroll := cloneMap(common)
			enroll["requestId"] = strings.Repeat("2", 32)
			enroll["requestNotAfter"] = deadline
			enroll["installationId"] = installID
			enroll["label"] = "log-test"
			res := request(t, srv, http.MethodPost, "/v1/enroll", enroll, map[string]string{
				"Authorization": "Invite " + invite,
				"Worklease-New-Installation-Authorization": "Bearer " + installToken,
			})
			if res.Code != http.StatusOK {
				t.Fatalf("enroll = %d: %s", res.Code, res.Body.String())
			}

			// Acquire with claim bearer secret.
			acq := cloneMap(common)
			acq["claimId"] = strings.Repeat("3", 32)
			acq["resources"] = []string{"coordination:log-item"}
			acq["agentId"] = "agent-1"
			acq["sessionId"] = "sess-1"
			acq["workKey"] = "key-1"
			acq["ttlMicros"] = int64(30_000_000)
			acq["maxHoldMicros"] = int64(60_000_000)
			acq["requestNotAfter"] = deadline
			res = request(t, srv, http.MethodPost, "/v1/claims/acquire", acq, map[string]string{
				"Authorization":                     "Bearer " + installToken,
				"Worklease-New-Claim-Authorization": "Bearer " + claimToken1,
			})
			if res.Code != http.StatusOK {
				t.Fatalf("acquire = %d: %s", res.Code, res.Body.String())
			}

			// Contending acquire -> 409 already-claimed.
			acq2 := cloneMap(acq)
			acq2["claimId"] = strings.Repeat("4", 32)
			res = request(t, srv, http.MethodPost, "/v1/claims/acquire", acq2, map[string]string{
				"Authorization":                     "Bearer " + installToken,
				"Worklease-New-Claim-Authorization": "Bearer " + claimToken2,
			})
			if res.Code != http.StatusConflict {
				t.Fatalf("contending acquire = %d: %s", res.Code, res.Body.String())
			}

			// Unknown route with secret-looking segment must log route=unknown.
			secretPath := "/v1/claims/" + strings.Repeat("d", 64)
			res = request(t, srv, http.MethodPost, secretPath, common, map[string]string{
				"Authorization": "Bearer " + installToken,
			})
			if res.Code != http.StatusBadRequest {
				t.Fatalf("unknown route = %d: %s", res.Code, res.Body.String())
			}

			// Trigger rate-limit on /healthz (limit is 1).
			_ = request(t, srv, http.MethodGet, "/healthz", nil, nil)
			res = request(t, srv, http.MethodGet, "/healthz", nil, nil)
			if res.Code != http.StatusTooManyRequests {
				t.Fatalf("second healthz = %d: %s", res.Code, res.Body.String())
			}

			output := logs.String()
			for name, secret := range map[string]string{
				"invite":       invite,
				"installToken": installToken,
				"claimToken1":  claimToken1,
				"claimToken2":  claimToken2,
				"unknownPath":  strings.Repeat("d", 64),
			} {
				if strings.Contains(output, secret) {
					t.Fatalf("log output leaked %s secret: %s", name, output)
				}
			}

			lines := strings.Split(strings.TrimSpace(output), "\n")
			if len(lines) < 5 {
				t.Fatalf("expected at least 5 log lines, got %d:\n%s", len(lines), output)
			}

			if format == "json" {
				var sawAcquireOK, sawContention, sawRateLimited, sawUnknown bool
				for _, line := range lines {
					var entry map[string]any
					if err := json.Unmarshal([]byte(line), &entry); err != nil {
						t.Fatalf("invalid JSON log line %q: %v", line, err)
					}
					for _, key := range []string{"route", "status", "duration", "protocol", "method"} {
						if _, ok := entry[key]; !ok {
							t.Fatalf("JSON log line missing %q: %s", key, line)
						}
					}
					route, _ := entry["route"].(string)
					status, _ := entry["status"].(float64)
					reasonCode, _ := entry["reason"].(string)
					instID, _ := entry["installationId"].(string)
					if route == "/v1/claims/acquire" && status == 200 && instID == installID {
						sawAcquireOK = true
					}
					if route == "/v1/claims/acquire" && status == 409 && reasonCode == reason.ReasonAlreadyClaimed {
						sawContention = true
					}
					if route == "/healthz" && status == 429 && reasonCode == reason.ReasonRateLimited {
						sawRateLimited = true
					}
					if route == "unknown" && status == 400 && reasonCode == reason.ReasonInvalidPath {
						sawUnknown = true
					}
				}
				if !sawAcquireOK || !sawContention || !sawRateLimited || !sawUnknown {
					t.Fatalf("missing expected structured JSON log entries: acquireOK=%v contention=%v rateLimited=%v unknown=%v\n%s",
						sawAcquireOK, sawContention, sawRateLimited, sawUnknown, output)
				}
			} else {
				for _, want := range []string{
					"route=/v1/claims/acquire",
					"status=200",
					"duration=",
					"reason=already-claimed",
					"reason=rate-limited",
					"route=unknown",
					"installationId=" + installID,
				} {
					if !strings.Contains(output, want) {
						t.Fatalf("text log missing %q:\n%s", want, output)
					}
				}
			}
		})
	}
}

func TestOperationalMetricsAdminRouteAndPrometheus(t *testing.T) {
	t.Parallel()
	certDir := t.TempDir()
	certPath, keyPath := writeSelfSignedCert(t, certDir, time.Now().Add(24*time.Hour))

	cfg := testConfig()
	cfg.HealthRate = 1
	cfg.TLSCert = certPath
	cfg.TLSKey = keyPath
	srv, adminInvite := newHostedTestServerWithConfig(t, cfg)
	if notAfter, ok := loadCertNotAfter(certPath); !ok {
		t.Fatal("failed to parse test cert")
	} else {
		srv.setTLSCertNotAfter(notAfter)
	}

	ctx := srv.service.ResponseContext()
	common := map[string]any{
		"protocolVersion":   ProtocolVersion,
		"authorityId":       ctx.AuthorityID,
		"expectedRestoreId": ctx.RestoreID,
	}
	deadline := time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)
	adminCred := strings.Repeat("a", 64)
	writeCred := strings.Repeat("b", 64)

	// Enroll admin.
	enroll := cloneMap(common)
	enroll["requestId"] = strings.Repeat("1", 32)
	enroll["requestNotAfter"] = deadline
	enroll["installationId"] = strings.Repeat("2", 32)
	enroll["label"] = "admin"
	if res := request(t, srv, http.MethodPost, "/v1/enroll", enroll, map[string]string{
		"Authorization": "Invite " + adminInvite,
		"Worklease-New-Installation-Authorization": "Bearer " + adminCred,
	}); res.Code != http.StatusOK {
		t.Fatalf("admin enroll = %d: %s", res.Code, res.Body.String())
	}

	// Issue and enroll a write-role installation.
	writeInvite := strings.Repeat("e", 64)
	issue := cloneMap(common)
	issue["operationId"] = strings.Repeat("3", 32)
	issue["requestNotAfter"] = deadline
	issue["inviteId"] = strings.Repeat("4", 32)
	issue["role"] = "write"
	issue["label"] = "writer"
	issue["inviteSha256"] = lease.HashSecret(writeInvite)
	if res := request(t, srv, http.MethodPost, "/v1/admin/invites/issue", issue, map[string]string{
		"Authorization": "Bearer " + adminCred,
	}); res.Code != http.StatusOK {
		t.Fatalf("issue invite = %d: %s", res.Code, res.Body.String())
	}
	enrollWrite := cloneMap(common)
	enrollWrite["requestId"] = strings.Repeat("5", 32)
	enrollWrite["requestNotAfter"] = deadline
	enrollWrite["installationId"] = strings.Repeat("6", 32)
	enrollWrite["label"] = "writer"
	if res := request(t, srv, http.MethodPost, "/v1/enroll", enrollWrite, map[string]string{
		"Authorization": "Invite " + writeInvite,
		"Worklease-New-Installation-Authorization": "Bearer " + writeCred,
	}); res.Code != http.StatusOK {
		t.Fatalf("writer enroll = %d: %s", res.Code, res.Body.String())
	}

	// Unauthenticated /healthz and /.well-known/worklease must not expose metrics.
	health := request(t, srv, http.MethodGet, "/healthz", nil, nil)
	if health.Code != http.StatusOK || health.Body.String() != `{"ok":true}` {
		t.Fatalf("healthz = %d %q", health.Code, health.Body.String())
	}
	meta := request(t, srv, http.MethodGet, "/.well-known/worklease", nil, nil)
	if meta.Code != http.StatusOK || strings.Contains(meta.Body.String(), "requestsTotal") || strings.Contains(meta.Body.String(), "activeClaims") {
		t.Fatalf("metadata exposed metrics: %s", meta.Body.String())
	}

	// Non-admin installation must be denied on /v1/admin/metrics.
	denied := request(t, srv, http.MethodPost, "/v1/admin/metrics", common, map[string]string{
		"Authorization": "Bearer " + writeCred,
	})
	if denied.Code != http.StatusForbidden {
		t.Fatalf("write installation on /v1/admin/metrics = %d: %s", denied.Code, denied.Body.String())
	}

	// Rate-limit /healthz once.
	rateLimited := request(t, srv, http.MethodGet, "/healthz", nil, nil)
	if rateLimited.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on second healthz, got %d", rateLimited.Code)
	}

	// Acquire, contend, release, re-acquire, and admin-revoke.
	claim1ID := strings.Repeat("7", 32)
	claim1Token := strings.Repeat("c", 64)
	acq := cloneMap(common)
	acq["claimId"] = claim1ID
	acq["resources"] = []string{"coordination:metrics"}
	acq["agentId"] = "agent-1"
	acq["sessionId"] = "sess-1"
	acq["workKey"] = "key-1"
	acq["ttlMicros"] = int64(30_000_000)
	acq["maxHoldMicros"] = int64(60_000_000)
	acq["requestNotAfter"] = deadline
	if res := request(t, srv, http.MethodPost, "/v1/claims/acquire", acq, map[string]string{
		"Authorization":                     "Bearer " + writeCred,
		"Worklease-New-Claim-Authorization": "Bearer " + claim1Token,
	}); res.Code != http.StatusOK {
		t.Fatalf("acquire 1 = %d: %s", res.Code, res.Body.String())
	}

	// Contention.
	acqContend := cloneMap(acq)
	acqContend["claimId"] = strings.Repeat("8", 32)
	if res := request(t, srv, http.MethodPost, "/v1/claims/acquire", acqContend, map[string]string{
		"Authorization":                     "Bearer " + writeCred,
		"Worklease-New-Claim-Authorization": "Bearer " + strings.Repeat("d", 64),
	}); res.Code != http.StatusConflict {
		t.Fatalf("contending acquire = %d: %s", res.Code, res.Body.String())
	}

	// Open an active /v1/watch and verify activeWatchers == 1 while open.
	watchCtx, cancelWatch := context.WithCancel(context.Background())
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		watchBody, _ := json.Marshal(map[string]any{
			"protocolVersion":   ProtocolVersion,
			"authorityId":       ctx.AuthorityID,
			"expectedRestoreId": ctx.RestoreID,
			"resources":         []string{"coordination:metrics"},
			"until":             "free",
			"timeoutMicros":     int64(10_000_000),
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/watch", bytes.NewReader(watchBody)).WithContext(watchCtx)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		req.Header.Set("Worklease-Protocol-Version", ProtocolVersion)
		req.Header.Set("Authorization", "Bearer "+writeCred)
		srv.Handler().ServeHTTP(httptest.NewRecorder(), req)
	}()

	// Wait until watcher is registered (observable state, bounded deadline).
	watchDeadline := time.Now().Add(2 * time.Second)
	for srv.watches.activeCount() < 1 {
		if time.Now().After(watchDeadline) {
			t.Fatal("watcher did not become active")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Query /v1/admin/metrics while claim and watcher are both active.
	adminRes := request(t, srv, http.MethodPost, "/v1/admin/metrics", common, map[string]string{
		"Authorization": "Bearer " + adminCred,
	})
	if adminRes.Code != http.StatusOK {
		t.Fatalf("admin metrics = %d: %s", adminRes.Code, adminRes.Body.String())
	}
	var env struct {
		OK     bool            `json:"ok"`
		Result MetricsSnapshot `json:"result"`
	}
	if err := json.Unmarshal(adminRes.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode admin metrics: %v", err)
	}
	snap := env.Result
	if !env.OK {
		t.Fatalf("admin metrics ok=false: %s", adminRes.Body.String())
	}
	if snap.ActiveClaims != 1 {
		t.Fatalf("ActiveClaims = %d, want 1", snap.ActiveClaims)
	}
	if snap.ActiveWatchers != 1 {
		t.Fatalf("ActiveWatchers = %d, want 1", snap.ActiveWatchers)
	}
	if snap.ClaimAcquiresTotal != 1 || snap.ClaimContentionsTotal != 1 {
		t.Fatalf("claim counters = acquires:%d contentions:%d, want 1,1", snap.ClaimAcquiresTotal, snap.ClaimContentionsTotal)
	}
	if snap.RateLimitedTotal < 1 {
		t.Fatalf("RateLimitedTotal = %d, want >= 1", snap.RateLimitedTotal)
	}
	if snap.ErrorsByReason[reason.ReasonAlreadyClaimed] != 1 {
		t.Fatalf("ErrorsByReason[already-claimed] = %d, want 1", snap.ErrorsByReason[reason.ReasonAlreadyClaimed])
	}
	if snap.SQLiteDBBytes <= 0 {
		t.Fatalf("SQLiteDBBytes = %d, want > 0", snap.SQLiteDBBytes)
	}
	if snap.TLSCertExpiryRemainingSeconds == nil || *snap.TLSCertExpiryRemainingSeconds <= 0 {
		t.Fatalf("TLSCertExpiryRemainingSeconds = %v, want > 0", snap.TLSCertExpiryRemainingSeconds)
	}

	// Release claim (also wakes watcher) and then acquire + admin revoke.
	rel := cloneMap(common)
	rel["claimId"] = claim1ID
	rel["revision"] = 1
	rel["operationId"] = strings.Repeat("9", 32)
	rel["requestNotAfter"] = deadline
	rel["reason"] = "done"
	if res := request(t, srv, http.MethodPost, "/v1/claims/release", rel, map[string]string{
		"Authorization":                 "Bearer " + writeCred,
		"Worklease-Claim-Authorization": "Bearer " + claim1Token,
	}); res.Code != http.StatusOK {
		t.Fatalf("release = %d: %s", res.Code, res.Body.String())
	}
	cancelWatch()
	<-watchDone

	claim2ID := strings.Repeat("f", 32)
	acq2 := cloneMap(acq)
	acq2["claimId"] = claim2ID
	if res := request(t, srv, http.MethodPost, "/v1/claims/acquire", acq2, map[string]string{
		"Authorization":                     "Bearer " + writeCred,
		"Worklease-New-Claim-Authorization": "Bearer " + strings.Repeat("9", 64),
	}); res.Code != http.StatusOK {
		t.Fatalf("acquire 2 = %d: %s", res.Code, res.Body.String())
	}
	revoke := cloneMap(common)
	revoke["claimId"] = claim2ID
	revoke["reason"] = "ops"
	revoke["operationId"] = strings.Repeat("a", 32)
	revoke["requestNotAfter"] = deadline
	if res := request(t, srv, http.MethodPost, "/v1/admin/claims/revoke", revoke, map[string]string{
		"Authorization": "Bearer " + adminCred,
	}); res.Code != http.StatusOK {
		t.Fatalf("revoke claim = %d: %s", res.Code, res.Body.String())
	}

	// Verify Prometheus handler output and method/path guards.
	mh := srv.MetricsHandler()
	notFound := httptest.NewRecorder()
	mh.ServeHTTP(notFound, httptest.NewRequest(http.MethodGet, "/other", nil))
	if notFound.Code != http.StatusNotFound {
		t.Fatalf("GET /other = %d, want 404", notFound.Code)
	}
	methodNotAllowed := httptest.NewRecorder()
	mh.ServeHTTP(methodNotAllowed, httptest.NewRequest(http.MethodPost, "/metrics", nil))
	if methodNotAllowed.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /metrics = %d, want 405", methodNotAllowed.Code)
	}

	promRec := httptest.NewRecorder()
	mh.ServeHTTP(promRec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if promRec.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d: %s", promRec.Code, promRec.Body.String())
	}
	if ct := promRec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("Content-Type = %q", ct)
	}
	promBody := promRec.Body.String()
	for _, want := range []string{
		`worklease_http_requests_total{route="/v1/claims/acquire",status="200"} 2`,
		`worklease_http_requests_total{route="/v1/claims/acquire",status="409"} 1`,
		`worklease_http_errors_total{reason="already-claimed"} 1`,
		`worklease_rate_limited_total 1`,
		`worklease_claim_acquires_total 2`,
		`worklease_claim_contentions_total 1`,
		`worklease_claim_releases_total 1`,
		`worklease_claim_revocations_total 1`,
		`worklease_active_claims 0`,
		`worklease_active_watchers 0`,
		`worklease_sqlite_db_bytes `,
		`worklease_sqlite_wal_bytes `,
		`worklease_tls_cert_expiry_remaining_seconds `,
	} {
		if !strings.Contains(promBody, want) {
			t.Fatalf("prometheus metrics missing %q:\n%s", want, promBody)
		}
	}
}

func TestLoadConfigLoggingAndMetricsBackwardCompatibility(t *testing.T) {
	t.Parallel()
	base := "home: /authority\nlisten: 127.0.0.1:8443\nallowInsecureHTTP: true\nadmittedPrefixes:\n  - \"coordination:\"\nmaxTTL: 1m\nmaxHold: 1h\nhealthRate: 10\nmetadataRate: 10\nenrollmentRate: 10\n"

	writeCfg := func(name, content string) string {
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	// Legacy config omitting logFormat and metricsListen remains valid.
	cfg, err := LoadConfig(writeCfg("legacy.yaml", base))
	if err != nil {
		t.Fatalf("legacy config rejected: %v", err)
	}
	if cfg.LogFormat != "" || cfg.MetricsListen != "" {
		t.Fatalf("unexpected defaults: logFormat=%q metricsListen=%q", cfg.LogFormat, cfg.MetricsListen)
	}

	// Config with logFormat and metricsListen loads cleanly.
	cfg, err = LoadConfig(writeCfg("observability.yaml", base+"logFormat: json\nmetricsListen: 127.0.0.1:9090\n"))
	if err != nil {
		t.Fatalf("observability config rejected: %v", err)
	}
	if cfg.LogFormat != "json" || cfg.MetricsListen != "127.0.0.1:9090" {
		t.Fatalf("parsed logFormat=%q metricsListen=%q", cfg.LogFormat, cfg.MetricsListen)
	}

	// Invalid logFormat, invalid metricsListen, and colliding metricsListen are rejected.
	for name, extra := range map[string]string{
		"bad-log-format":     "logFormat: xml\n",
		"bad-metrics-listen": "metricsListen: not-a-hostport\n",
		"colliding-listen":   "metricsListen: 127.0.0.1:8443\n",
	} {
		if _, err := LoadConfig(writeCfg(name+".yaml", base+extra)); err == nil {
			t.Fatalf("%s unexpectedly accepted", name)
		}
	}
}

func TestServeMetricsListenerLifecycle(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.Listen = "127.0.0.1:0"
	cfg.MetricsListen = "127.0.0.1:0"
	cfg.LogFormat = "json"
	srv, _ := newHostedTestServerWithConfig(t, cfg)
	logs := &lockedBuffer{}
	logger, err := NewLogger(logs, "json")
	if err != nil {
		t.Fatal(err)
	}
	srv.logger = logger

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, true) }()

	// Wait for the "metrics listening" JSON log line to discover the bound port.
	var metricsAddr string
	deadline := time.Now().Add(2 * time.Second)
	for metricsAddr == "" {
		if time.Now().After(deadline) {
			t.Fatalf("metrics listener did not report ready; logs=%s", logs.String())
		}
		for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
			if line == "" {
				continue
			}
			var entry map[string]any
			if json.Unmarshal([]byte(line), &entry) == nil && entry["msg"] == "metrics listening" {
				if addr, ok := entry["address"].(string); ok {
					metricsAddr = addr
					break
				}
			}
		}
		if metricsAddr == "" {
			time.Sleep(5 * time.Millisecond)
		}
	}

	resp, err := (&http.Client{Timeout: time.Second}).Get("http://" + metricsAddr + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics status = %d", resp.StatusCode)
	}
	var body bytes.Buffer
	_, _ = body.ReadFrom(resp.Body)
	if !strings.Contains(body.String(), "worklease_active_claims 0") {
		t.Fatalf("unexpected /metrics body: %s", body.String())
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Serve shutdown: %v", err)
	}
}

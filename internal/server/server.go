// Package server implements the frozen worklease-http/1 authority transport.
package server

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/brettinternet/worklease/internal/gc"
	"github.com/brettinternet/worklease/internal/lease"
	"github.com/brettinternet/worklease/internal/reason"
	"github.com/brettinternet/worklease/internal/store"
	"github.com/brettinternet/worklease/internal/watch"
	"gopkg.in/yaml.v3"
)

const (
	ProtocolVersion              = "worklease-http/1"
	maxRequestBody               = 1 << 20
	maxResponseBody              = 4 << 20
	defaultMaxLimiterEntries     = 4096
	defaultAuthenticatedRate     = 1200
	defaultMaxConcurrentWatches  = 256
	defaultMaxWatchesPerInstall  = 32
	limiterWindow                = time.Minute
	limiterSaturatedSweepSpacing = time.Second
)

type Config struct {
	Home                      string   `yaml:"home"`
	Listen                    string   `yaml:"listen"`
	AdvertisedEndpoint        string   `yaml:"advertisedEndpoint"`
	TLSCert                   string   `yaml:"tlsCert"`
	TLSKey                    string   `yaml:"tlsKey"`
	Prefixes                  []string `yaml:"admittedPrefixes"`
	MaxTTL                    string   `yaml:"maxTTL"`
	MaxTTLMicros              int64    `yaml:"maxTTLMicros"`
	MaxHold                   string   `yaml:"maxHold"`
	MaxHoldMicros             int64    `yaml:"maxHoldMicros"`
	ShutdownTimeout           string   `yaml:"shutdownTimeout"`
	GCInterval                string   `yaml:"gcInterval"`
	GCRetentionDays           float64  `yaml:"gcRetentionDays"`
	HealthRate                int      `yaml:"healthRate"`
	MetadataRate              int      `yaml:"metadataRate"`
	EnrollmentRate            int      `yaml:"enrollmentRate"`
	AuthenticatedRate         int      `yaml:"authenticatedRate"`
	MaxConcurrentWatches      int      `yaml:"maxConcurrentWatches"`
	MaxWatchesPerInstallation int      `yaml:"maxWatchesPerInstallation"`
	LogFormat                 string   `yaml:"logFormat"`
	MetricsListen             string   `yaml:"metricsListen"`
	AllowInsecureHTTP         bool     `yaml:"allowInsecureHTTP"`
	RateLimits                struct {
		Health        int `yaml:"health"`
		Metadata      int `yaml:"metadata"`
		Enrollment    int `yaml:"enrollment"`
		Authenticated int `yaml:"authenticated"`
	} `yaml:"rateLimits"`
}

func LoadConfig(path string) (Config, error) {
	path = filepath.Clean(strings.TrimSpace(path))
	if path == "" {
		return Config{}, reason.New(reason.ReasonConfigMissing, "server configuration file is required")
	}
	if err := store.ValidateHostedPrivateFile(path); err != nil {
		return Config{}, reason.New(reason.ReasonConfigInvalid, "server configuration is unsafe")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, reason.New(reason.ReasonConfigInvalid, "cannot read server configuration")
	}
	var node yaml.Node
	if err := yaml.Unmarshal(data, &node); err != nil {
		return Config{}, reason.New(reason.ReasonConfigInvalid, "server configuration is invalid")
	}
	if len(node.Content) == 0 {
		return Config{}, reason.New(reason.ReasonConfigInvalid, "server configuration must be an object")
	}
	root := node.Content[0]
	if root.Kind != yaml.MappingNode {
		return Config{}, reason.New(reason.ReasonConfigInvalid, "server configuration must be an object")
	}
	known := map[string]bool{
		"home": true, "listen": true, "listenAddress": true, "advertisedEndpoint": true,
		"tlsCert": true, "tlsKey": true, "tlsCertFile": true, "tlsKeyFile": true,
		"admittedPrefixes": true, "prefixes": true, "maxTTL": true, "maxTTLMicros": true,
		"maxHold": true, "maxHoldMicros": true, "shutdownTimeout": true,
		"gcInterval": true, "gcRetentionDays": true,
		"healthRate": true, "metadataRate": true, "enrollmentRate": true,
		"authenticatedRate": true, "maxConcurrentWatches": true, "maxWatchesPerInstallation": true,
		"logFormat": true, "metricsListen": true,
		"allowInsecureHTTP": true, "rateLimits": true,
	}
	seen := map[string]bool{}
	for i := 0; i < len(root.Content); i += 2 {
		name := root.Content[i].Value
		if name == "" || !known[name] {
			return Config{}, reason.New(reason.ReasonConfigInvalid, "unknown server configuration field")
		}
		if seen[name] {
			return Config{}, reason.New(reason.ReasonConfigInvalid, "duplicate server configuration field")
		}
		seen[name] = true
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return Config{}, reason.New(reason.ReasonConfigInvalid, "server configuration is invalid")
	}
	// Accept the deployment-facing aliases while keeping the parser strict.
	var raw map[string]any
	_ = yaml.Unmarshal(data, &raw)
	for _, aliases := range [][2]string{{"listen", "listenAddress"}, {"tlsCert", "tlsCertFile"}, {"tlsKey", "tlsKeyFile"}, {"admittedPrefixes", "prefixes"}} {
		if _, left := raw[aliases[0]]; left {
			if _, right := raw[aliases[1]]; right {
				return Config{}, reason.New(reason.ReasonConfigInvalid, "conflicting server configuration aliases")
			}
		}
	}
	if cfg.Listen == "" {
		if v, ok := raw["listenAddress"].(string); ok {
			cfg.Listen = v
		}
	}
	if cfg.TLSCert == "" {
		if v, ok := raw["tlsCertFile"].(string); ok {
			cfg.TLSCert = v
		}
	}
	if cfg.TLSKey == "" {
		if v, ok := raw["tlsKeyFile"].(string); ok {
			cfg.TLSKey = v
		}
	}
	if rawLimits, present := raw["rateLimits"]; present {
		limits, ok := rawLimits.(map[string]any)
		if !ok {
			return Config{}, reason.New(reason.ReasonConfigInvalid, "rateLimits must be an object")
		}
		for name := range limits {
			if name != "health" && name != "metadata" && name != "enrollment" && name != "authenticated" {
				return Config{}, reason.New(reason.ReasonConfigInvalid, "unknown rateLimits field")
			}
		}
		for _, pair := range [][2]string{{"healthRate", "health"}, {"metadataRate", "metadata"}, {"enrollmentRate", "enrollment"}, {"authenticatedRate", "authenticated"}} {
			if _, direct := raw[pair[0]]; direct {
				if _, nested := limits[pair[1]]; nested {
					return Config{}, reason.New(reason.ReasonConfigInvalid, "conflicting rate limit fields")
				}
			}
		}
		if _, nested := limits["authenticated"]; nested && cfg.RateLimits.Authenticated <= 0 {
			return Config{}, reason.New(reason.ReasonConfigInvalid, "rateLimits.authenticated must be positive")
		}
	}
	if _, present := raw["authenticatedRate"]; present && cfg.AuthenticatedRate <= 0 {
		return Config{}, reason.New(reason.ReasonConfigInvalid, "authenticatedRate must be positive")
	}
	if _, present := raw["maxConcurrentWatches"]; present && cfg.MaxConcurrentWatches <= 0 {
		return Config{}, reason.New(reason.ReasonConfigInvalid, "maxConcurrentWatches must be positive")
	}
	if _, present := raw["maxWatchesPerInstallation"]; present && cfg.MaxWatchesPerInstallation <= 0 {
		return Config{}, reason.New(reason.ReasonConfigInvalid, "maxWatchesPerInstallation must be positive")
	}
	if cfg.HealthRate == 0 {
		cfg.HealthRate = cfg.RateLimits.Health
	}
	if cfg.MetadataRate == 0 {
		cfg.MetadataRate = cfg.RateLimits.Metadata
	}
	if cfg.EnrollmentRate == 0 {
		cfg.EnrollmentRate = cfg.RateLimits.Enrollment
	}
	if cfg.AuthenticatedRate == 0 {
		cfg.AuthenticatedRate = cfg.RateLimits.Authenticated
	}
	if len(cfg.Prefixes) == 0 {
		if v, ok := raw["prefixes"].([]any); ok {
			for _, x := range v {
				if s, ok := x.(string); ok {
					cfg.Prefixes = append(cfg.Prefixes, s)
				}
			}
		}
	}
	return cfg, validateConfig(cfg, true)
}

func parseDuration(v string, micros int64, name string) (time.Duration, error) {
	if micros != 0 {
		if micros < 0 {
			return 0, reason.New(reason.ReasonConfigInvalid, name+" must be positive")
		}
		return time.Duration(micros) * time.Microsecond, nil
	}
	if strings.TrimSpace(v) == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil || d <= 0 {
		return 0, reason.New(reason.ReasonConfigInvalid, name+" is invalid")
	}
	return d, nil
}
func validateConfig(c Config, allowInsecureHTTP bool) error {
	if strings.TrimSpace(c.Home) == "" {
		return reason.New(reason.ReasonConfigInvalid, "home is required")
	}
	if strings.TrimSpace(c.Listen) == "" {
		return reason.New(reason.ReasonConfigInvalid, "listen is required")
	}
	listenHost, _, err := net.SplitHostPort(c.Listen)
	if err != nil || listenHost == "" {
		return reason.New(reason.ReasonConfigInvalid, "listen must be HOST:PORT")
	}
	if ip := net.ParseIP(listenHost); ip != nil && ip.IsUnspecified() && strings.TrimSpace(c.AdvertisedEndpoint) == "" {
		return reason.New(reason.ReasonConfigInvalid, "advertisedEndpoint is required when listen uses a wildcard address")
	}
	if c.AdvertisedEndpoint != "" {
		endpoint, err := url.Parse(c.AdvertisedEndpoint)
		if err != nil || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || endpoint.Path != "" {
			return reason.New(reason.ReasonConfigInvalid, "advertisedEndpoint must be an origin URL")
		}
		expectedScheme := "https"
		if c.AllowInsecureHTTP {
			expectedScheme = "http"
		}
		if endpoint.Scheme != expectedScheme {
			return reason.New(reason.ReasonConfigInvalid, "advertisedEndpoint scheme does not match server transport")
		}
		if ip := net.ParseIP(endpoint.Hostname()); ip != nil && ip.IsUnspecified() {
			return reason.New(reason.ReasonConfigInvalid, "advertisedEndpoint must not use a wildcard address")
		}
		if endpointPort := endpoint.Port(); endpointPort != "" {
			port, portErr := strconv.Atoi(endpointPort)
			if portErr != nil || port < 1 || port > 65535 {
				return reason.New(reason.ReasonConfigInvalid, "advertisedEndpoint port must be between 1 and 65535")
			}
		}
	}
	if len(c.Prefixes) == 0 {
		return reason.New(reason.ReasonConfigInvalid, "admittedPrefixes is required")
	}
	ttl, e := parseDuration(c.MaxTTL, c.MaxTTLMicros, "maxTTL")
	if e != nil || ttl == 0 {
		if e != nil {
			return e
		}
		return reason.New(reason.ReasonConfigInvalid, "maxTTL is required")
	}
	hold, e := parseDuration(c.MaxHold, c.MaxHoldMicros, "maxHold")
	if e != nil || hold == 0 {
		if e != nil {
			return e
		}
		return reason.New(reason.ReasonConfigInvalid, "maxHold is required")
	}
	if ttl < time.Second || ttl > time.Hour || hold < time.Second || hold > 24*time.Hour {
		return reason.New(reason.ReasonConfigInvalid, "TTL and hold bounds are invalid")
	}
	if c.HealthRate <= 0 || c.MetadataRate <= 0 || c.EnrollmentRate <= 0 {
		return reason.New(reason.ReasonConfigInvalid, "health, metadata, and enrollment rate limits must be positive")
	}
	if c.AuthenticatedRate < 0 {
		return reason.New(reason.ReasonConfigInvalid, "authenticatedRate must be positive")
	}
	if c.MaxConcurrentWatches < 0 {
		return reason.New(reason.ReasonConfigInvalid, "maxConcurrentWatches must be positive")
	}
	if c.MaxWatchesPerInstallation < 0 {
		return reason.New(reason.ReasonConfigInvalid, "maxWatchesPerInstallation must be positive")
	}
	if c.MaxConcurrentWatches > 0 && c.MaxWatchesPerInstallation > c.MaxConcurrentWatches {
		return reason.New(reason.ReasonConfigInvalid, "maxWatchesPerInstallation must not exceed maxConcurrentWatches")
	}
	gcInterval, e := parseDuration(c.GCInterval, 0, "gcInterval")
	if e != nil {
		return e
	}
	if c.GCRetentionDays != 0 {
		if gcInterval == 0 {
			return reason.New(reason.ReasonConfigInvalid, "gcRetentionDays requires gcInterval")
		}
		if math.IsNaN(c.GCRetentionDays) || math.IsInf(c.GCRetentionDays, 0) || c.GCRetentionDays <= 0 || c.GCRetentionDays > 36500 {
			return reason.New(reason.ReasonConfigInvalid, "gcRetentionDays must be greater than 0 and at most 36500")
		}
	}
	if format := normalizeLogFormat(c.LogFormat); format != "" && format != "text" && format != "json" {
		return reason.New(reason.ReasonConfigInvalid, "logFormat must be text or json")
	}
	if metricsAddr := strings.TrimSpace(c.MetricsListen); metricsAddr != "" {
		metricsHost, metricsPort, err := net.SplitHostPort(metricsAddr)
		if err != nil || metricsHost == "" {
			return reason.New(reason.ReasonConfigInvalid, "metricsListen must be HOST:PORT")
		}
		if metricsPort != "0" && metricsAddr == strings.TrimSpace(c.Listen) {
			return reason.New(reason.ReasonConfigInvalid, "metricsListen must not match listen")
		}
	}
	if !allowInsecureHTTP && (c.TLSCert == "" || c.TLSKey == "") {
		return reason.New(reason.ReasonConfigInvalid, "TLS certificate and key are required")
	}
	if c.TLSCert != "" && c.TLSKey != "" {
		if err := store.ValidateHostedPrivateFile(c.TLSCert); err != nil {
			return reason.New(reason.ReasonConfigInvalid, "TLS certificate is unsafe")
		}
		if err := store.ValidateHostedPrivateFile(c.TLSKey); err != nil {
			return reason.New(reason.ReasonConfigInvalid, "TLS key is unsafe")
		}
	}
	return nil
}

type RateConfig struct{ Health, Metadata, Enrollment, Authenticated int }
type Server struct {
	cfg             Config
	service         *lease.Service
	store           *store.Store
	lock            *store.HostedLock
	changes         *watch.Broadcaster
	http            *http.Server
	metricsHTTP     *http.Server
	cancel          context.CancelFunc
	onListening     func()
	rates           *limiter
	watches         *watchLimiter
	metrics         *serverMetrics
	logger          *slog.Logger
	shutdown        time.Duration
	maxTTL          time.Duration
	maxHold         time.Duration
	gcInterval      time.Duration
	gcRetentionDays float64
	tlsMu           sync.RWMutex
	tlsNotAfter     time.Time
}

func New(ctx context.Context, cfg Config, allowInsecureHTTP bool, logger *slog.Logger) (*Server, error) {
	if err := validateConfig(cfg, allowInsecureHTTP); err != nil {
		return nil, err
	}
	if err := store.ValidateHostedHome(cfg.Home); err != nil {
		return nil, err
	}
	lock, err := store.AcquireHostedLock(ctx, cfg.Home)
	if err != nil {
		return nil, err
	}
	changes := watch.NewBroadcaster()
	st, err := store.Open(ctx, cfg.Home, store.Options{HostedWriter: true, RequireHostedReady: true, HostedLock: lock, OnCommit: changes.Notify})
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	ttl, _ := parseDuration(cfg.MaxTTL, cfg.MaxTTLMicros, "maxTTL")
	hold, _ := parseDuration(cfg.MaxHold, cfg.MaxHoldMicros, "maxHold")
	svc, err := lease.NewRemote(st, nil, nil, lease.Defaults{TTL: ttl, PollInterval: watch.DefaultPoll}, lease.RemotePolicy{Prefixes: cfg.Prefixes, MaxTTL: ttl, MaxHold: hold})
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	shutdown := 5 * time.Second
	if d, e := parseDuration(cfg.ShutdownTimeout, 0, "shutdownTimeout"); e == nil && d > 0 {
		shutdown = d
	}
	if shutdown > 30*time.Second {
		shutdown = 30 * time.Second
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	authRate := cfg.AuthenticatedRate
	if authRate == 0 {
		authRate = defaultAuthenticatedRate
	}
	gcInterval, _ := parseDuration(cfg.GCInterval, 0, "gcInterval")
	s := &Server{
		cfg:     cfg,
		service: svc,
		store:   st,
		lock:    lock,
		changes: changes,
		rates: &limiter{
			limits: RateConfig{
				Health:        cfg.HealthRate,
				Metadata:      cfg.MetadataRate,
				Enrollment:    cfg.EnrollmentRate,
				Authenticated: authRate,
			},
		},
		watches:         newWatchLimiter(cfg.MaxConcurrentWatches, cfg.MaxWatchesPerInstallation),
		metrics:         newServerMetrics(),
		logger:          logger,
		shutdown:        shutdown,
		maxTTL:          ttl,
		maxHold:         hold,
		gcInterval:      gcInterval,
		gcRetentionDays: cfg.GCRetentionDays,
	}
	if !allowInsecureHTTP && cfg.TLSCert != "" {
		if notAfter, ok := loadCertNotAfter(cfg.TLSCert); ok {
			s.setTLSCertNotAfter(notAfter)
		}
	}
	s.http = &http.Server{Addr: cfg.Listen, Handler: s.handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 35 * time.Second, WriteTimeout: 35 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	if metricsAddr := strings.TrimSpace(cfg.MetricsListen); metricsAddr != "" {
		s.metricsHTTP = &http.Server{Addr: metricsAddr, Handler: s.MetricsHandler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 8 << 10}
	}
	return s, nil
}

// Handler exposes the protocol handler for embedding and transport tests.
func (s *Server) Handler() http.Handler { return s.handler() }

// SetOnListening registers a callback invoked once Serve has bound its
// listeners and is ready to accept connections.
func (s *Server) SetOnListening(fn func()) { s.onListening = fn }

func (s *Server) Serve(ctx context.Context, allowInsecureHTTP bool) error {
	defer func() { _ = s.store.Close() }()
	if ctx == nil {
		ctx = context.Background()
	}
	requestCtx, cancelRequests := context.WithCancel(context.Background())
	s.cancel = cancelRequests
	s.http.BaseContext = func(net.Listener) context.Context { return requestCtx }
	defer cancelRequests()
	listener, err := net.Listen("tcp", s.http.Addr)
	if err != nil {
		return err
	}
	transport := "http"
	serveListener := listener
	if !allowInsecureHTTP {
		certificate, loadErr := tls.LoadX509KeyPair(s.cfg.TLSCert, s.cfg.TLSKey)
		if loadErr != nil {
			_ = listener.Close()
			return loadErr
		}
		if notAfter, ok := certNotAfterFromTLS(certificate); ok {
			s.setTLSCertNotAfter(notAfter)
		}
		transport = "https"
		tlsConfig := &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}}
		serveListener = tls.NewListener(listener, tlsConfig)
	}
	var metricsListener net.Listener
	if s.metricsHTTP != nil {
		metricsListener, err = net.Listen("tcp", s.metricsHTTP.Addr)
		if err != nil {
			_ = serveListener.Close()
			return err
		}
		s.metricsHTTP.BaseContext = func(net.Listener) context.Context { return requestCtx }
	}
	endpoint := strings.TrimSpace(s.cfg.AdvertisedEndpoint)
	if endpoint == "" {
		endpoint = transport + "://" + listener.Addr().String()
	}
	s.logger.Info("listening", "address", listener.Addr().String(), "transport", transport, "advertisedEndpoint", endpoint)
	if s.onListening != nil {
		s.onListening()
	}
	var gcWG sync.WaitGroup
	var cancelGC context.CancelFunc
	if s.gcInterval > 0 {
		var gcCtx context.Context
		gcCtx, cancelGC = context.WithCancel(context.Background())
		retentionDays := s.gcRetentionDays
		if retentionDays == 0 {
			retentionDays = gc.DefaultRetentionDays
		}
		s.logger.Info("scheduled gc enabled", "interval", s.gcInterval, "retentionDays", retentionDays)
		gcWG.Add(1)
		go func() {
			defer gcWG.Done()
			s.runScheduledGC(gcCtx)
		}()
		defer func() {
			cancelGC()
			gcWG.Wait()
		}()
	}
	errc := make(chan error, 2)
	go func() { errc <- s.http.Serve(serveListener) }()
	if metricsListener != nil {
		s.logger.Info("metrics listening", "address", metricsListener.Addr().String())
		go func() { errc <- s.metricsHTTP.Serve(metricsListener) }()
	}
	shutdownServers := func() {
		shutdownCtx, stopShutdown := context.WithTimeout(context.Background(), s.shutdown)
		err := s.http.Shutdown(shutdownCtx)
		if s.metricsHTTP != nil {
			if metricsErr := s.metricsHTTP.Shutdown(shutdownCtx); metricsErr != nil {
				_ = s.metricsHTTP.Close()
			}
		}
		stopShutdown()
		if err != nil {
			cancelRequests()
			_ = s.http.Close()
		}
	}
	select {
	case err := <-errc:
		shutdownServers()
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		if cancelGC != nil {
			cancelGC()
		}
		// First stop admission and allow ordinary in-flight requests to drain.
		// At the bounded deadline, cancel long polls and force-close stragglers.
		shutdownServers()
		select {
		case serveErr := <-errc:
			if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
				return serveErr
			}
		case <-time.After(s.shutdown):
			cancelRequests()
			_ = s.http.Close()
			if s.metricsHTTP != nil {
				_ = s.metricsHTTP.Close()
			}
		}
		return nil
	}
}
func (s *Server) runScheduledGC(ctx context.Context) {
	ticker := time.NewTicker(s.gcInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.runScheduledGCTick(ctx)
		}
	}
}

func (s *Server) runScheduledGCTick(ctx context.Context) {
	now := time.Now().UTC()
	var result gc.Result
	var skippedRecovery bool
	err := s.store.WriteAt(ctx, now, func(tx *store.Tx) error {
		var recoveryMode int
		if err := tx.QueryRowContext(ctx, `SELECT recovery_mode FROM recovery_state WHERE singleton=1`).Scan(&recoveryMode); err != nil {
			return err
		}
		if recoveryMode != 0 {
			skippedRecovery = true
			return nil
		}
		var collectErr error
		result, collectErr = gc.NewTransaction(tx).Collect(ctx, gc.Request{
			RetentionDays: s.gcRetentionDays,
			Apply:         true,
			Now:           now,
		})
		return collectErr
	})
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Error("scheduled gc failed", "error", err)
		}
		return
	}
	if skippedRecovery {
		return
	}
	if len(result.Retired) > 0 || len(result.Collected) > 0 {
		s.logger.Info("scheduled gc applied", "retired", sumSummaries(result.Retired), "collected", sumSummaries(result.Collected), "prunedThrough", result.PrunedThrough)
	}
}

func sumSummaries(values map[string]gc.Summary) int {
	total := 0
	for _, v := range values {
		total += v.Count
	}
	return total
}

func (s *Server) Close() error {
	if s.cancel != nil {
		s.cancel()
	}
	if s.metricsHTTP != nil {
		_ = s.metricsHTTP.Close()
	}
	if s.http != nil {
		_ = s.http.Close()
	}
	if s.store != nil {
		return s.store.Close()
	}
	if s.lock != nil {
		return s.lock.Close()
	}
	return nil
}

type limiter struct {
	mu         sync.Mutex
	limits     RateConfig
	windows    map[string]window
	maxEntries int
	lastSweep  time.Time
	now        func() time.Time
}
type window struct {
	at time.Time
	n  int
}

func (l *limiter) currentTime() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}

func (l *limiter) allow(bucket, source string) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.windows == nil {
		l.windows = map[string]window{}
	}
	limit := 0
	switch bucket {
	case "health":
		limit = l.limits.Health
	case "metadata":
		limit = l.limits.Metadata
	case "enroll":
		limit = l.limits.Enrollment
	case "authenticated", "renewal":
		limit = l.limits.Authenticated
	}
	if limit <= 0 {
		return true, 0
	}
	maxEntries := l.maxEntries
	if maxEntries <= 0 {
		maxEntries = defaultMaxLimiterEntries
	}
	now := l.currentTime()
	if len(l.windows) > 0 && (now.Sub(l.lastSweep) >= limiterWindow || (len(l.windows) >= maxEntries && now.Sub(l.lastSweep) >= limiterSaturatedSweepSpacing)) {
		for k, v := range l.windows {
			if now.Sub(v.at) >= limiterWindow {
				delete(l.windows, k)
			}
		}
		l.lastSweep = now
	}
	key := bucket + "\x00" + source
	w, exists := l.windows[key]
	if !exists && len(l.windows) >= maxEntries {
		key = bucket + "\x00*"
		w, exists = l.windows[key]
		if !exists {
			l.evictOldest()
		}
	}
	if !exists || now.Sub(w.at) >= limiterWindow {
		w = window{at: now}
	}
	if w.n >= limit {
		retry := int((limiterWindow - now.Sub(w.at) + time.Second - 1) / time.Second)
		if retry < 1 {
			retry = 1
		}
		return false, retry
	}
	w.n++
	l.windows[key] = w
	return true, 0
}

func (l *limiter) evictOldest() {
	var oldestKey string
	var oldestAt time.Time
	first := true
	for k, v := range l.windows {
		if first || v.at.Before(oldestAt) {
			oldestKey = k
			oldestAt = v.at
			first = false
		}
	}
	if !first {
		delete(l.windows, oldestKey)
	}
}

type watchLimiter struct {
	mu              sync.Mutex
	maxGlobal       int
	maxPerInstall   int
	activeGlobal    int
	activeByInstall map[string]int
}

func newWatchLimiter(maxGlobal, maxPerInstall int) *watchLimiter {
	if maxGlobal <= 0 {
		maxGlobal = defaultMaxConcurrentWatches
	}
	if maxPerInstall <= 0 {
		maxPerInstall = defaultMaxWatchesPerInstall
	}
	return &watchLimiter{
		maxGlobal:       maxGlobal,
		maxPerInstall:   maxPerInstall,
		activeByInstall: map[string]int{},
	}
}

func (w *watchLimiter) acquire(installationID string) (bool, string) {
	if w == nil {
		return true, ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.activeGlobal >= w.maxGlobal {
		return false, "global concurrent watch limit exceeded"
	}
	if w.activeByInstall[installationID] >= w.maxPerInstall {
		return false, "per-installation concurrent watch limit exceeded"
	}
	w.activeGlobal++
	w.activeByInstall[installationID]++
	return true, ""
}

func (w *watchLimiter) release(installationID string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.activeGlobal > 0 {
		w.activeGlobal--
	}
	if n := w.activeByInstall[installationID]; n <= 1 {
		delete(w.activeByInstall, installationID)
	} else {
		w.activeByInstall[installationID] = n - 1
	}
}

func (w *watchLimiter) activeCount() int64 {
	if w == nil {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return int64(w.activeGlobal)
}

type rateLimitError struct {
	err        error
	retryAfter int
}

func (e *rateLimitError) Error() string { return e.err.Error() }
func (e *rateLimitError) Unwrap() error { return e.err }

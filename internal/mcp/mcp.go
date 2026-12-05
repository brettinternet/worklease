package mcp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/brettinternet/worklease/internal/authority"
	"github.com/brettinternet/worklease/internal/config"
	"github.com/brettinternet/worklease/internal/handle"
	"github.com/brettinternet/worklease/internal/instructions"
	"github.com/brettinternet/worklease/internal/lease"
	"github.com/brettinternet/worklease/internal/output"
	"github.com/brettinternet/worklease/internal/reason"
	"github.com/brettinternet/worklease/internal/resource"
	"github.com/brettinternet/worklease/internal/store"
	watchpkg "github.com/brettinternet/worklease/internal/watch"
)

type Options struct {
	Home, AgentID, SessionID string
	TTL, PollInterval        time.Duration
	Profile                  *config.Profile
	ProfileName              string
}
type runtimeLease struct {
	ref, path, profileName string
	profile                *config.Profile
	ttl                    time.Duration
	holdUntil              time.Time
	ctx                    context.Context
	cancel                 context.CancelFunc
	stop                   chan struct{}
	done                   chan struct{}
	status                 string
}

func NewServer(opts Options) (*Server, error) {
	if strings.TrimSpace(opts.Home) == "" {
		return nil, reason.New(reason.ReasonHomeUnsafe, "authority home is required")
	}
	if opts.TTL == 0 {
		opts.TTL = config.DefaultTTL
	}
	if opts.PollInterval == 0 {
		opts.PollInterval = config.DefaultPollInterval
	}
	if opts.SessionID == "" {
		opts.SessionID = opID()
	}
	s := &Server{options: opts, requests: map[string]*requestState{}, seen: map[string]struct{}{}, leases: map[string]*runtimeLease{}, bindings: map[string]authorityBinding{}, remotePool: map[string]*pooledRemote{}}
	if opts.Profile != nil {
		profile := *opts.Profile
		if profile.Name == "" {
			profile.Name = opts.ProfileName
		}
		poolName := opts.ProfileName
		if poolName == "" {
			poolName = profile.Name
		}
		pending := authority.NewFilePendingStore(filepath.Join(opts.Home, "pending", opts.ProfileName))
		client, err := authority.NewHTTPClient(profile, pending, nil)
		if err != nil {
			return nil, err
		}
		remote, err := authority.NewRemoteAuthority(client)
		if err != nil {
			client.CloseIdleConnections()
			return nil, err
		}
		s.remote, s.remoteClient, s.profile = remote, client, &profile
		if poolName != "" {
			s.remotePool[poolName] = &pooledRemote{profile: profile, client: client, authority: remote}
		}
	}
	return s, nil
}

type serviceBundle struct {
	authority   authority.Authority
	svc         *lease.Service
	st          *store.Store
	id          string
	remote      bool
	profile     *config.Profile
	profileName string
	client      *authority.HTTPClient
}

func (b serviceBundle) Close() {
	if b.st != nil {
		_ = b.st.Close()
	}
}

func (s *Server) ensureRemoteCredential() error {
	if s.profile != nil {
		if _, err := os.Stat(s.profile.Credential.Path); os.IsNotExist(err) {
			return reason.New(reason.ReasonAuthenticationRequired, "remote installation is not enrolled")
		}
	}
	return nil
}

func (s *Server) open(ctx context.Context, write bool) (serviceBundle, error) {
	if s.remote != nil {
		if err := s.ensureRemoteCredential(); err != nil {
			return serviceBundle{}, err
		}
		name := s.options.ProfileName
		if name == "" {
			name = s.profile.Name
		}
		return serviceBundle{authority: s.remote, id: s.profile.AuthorityID, remote: true, profile: s.profile, profileName: name, client: s.remoteClient}, nil
	}
	st, e := store.Open(ctx, s.options.Home, store.Options{ReadOnly: !write})
	if e != nil {
		return serviceBundle{}, e
	}
	svc := lease.New(st, nil, nil, lease.Defaults{TTL: s.options.TTL, PollInterval: s.options.PollInterval})
	local, e := authority.NewLocalAuthority(svc, st, s.options.PollInterval)
	if e != nil {
		_ = st.Close()
		return serviceBundle{}, e
	}
	return serviceBundle{authority: local, svc: svc, st: st, id: st.AuthorityID(), profileName: config.LocalProfileName}, nil
}

func (s *Server) openNamedAuthority(ctx context.Context, name string, expected *config.Profile, write bool) (serviceBundle, error) {
	if name == "" || name == config.LocalProfileName {
		st, err := store.Open(ctx, s.options.Home, store.Options{ReadOnly: !write})
		if err != nil {
			return serviceBundle{}, err
		}
		svc := lease.New(st, nil, nil, lease.Defaults{TTL: s.options.TTL, PollInterval: s.options.PollInterval})
		local, err := authority.NewLocalAuthority(svc, st, s.options.PollInterval)
		if err != nil {
			_ = st.Close()
			return serviceBundle{}, err
		}
		return serviceBundle{authority: local, svc: svc, st: st, id: st.AuthorityID(), profileName: config.LocalProfileName}, nil
	}
	profiles, _, err := config.LoadProfiles(config.UserProfilePaths(os.Getenv))
	if err != nil {
		return serviceBundle{}, err
	}
	profile, ok := profiles[name]
	if !ok || expected != nil && profile != *expected {
		return serviceBundle{}, reason.New(reason.ReasonAuthorityMismatch, "authority profile changed or is no longer trusted")
	}
	if expected != nil {
		profile = *expected
	}
	remote, client, err := s.remoteForProfile(name, profile)
	if err != nil {
		return serviceBundle{}, err
	}
	return serviceBundle{authority: remote, id: profile.AuthorityID, remote: true, profile: &profile, profileName: name, client: client}, nil
}

func (s *Server) remoteForProfile(name string, profile config.Profile) (authority.Authority, *authority.HTTPClient, error) {
	if profile.Name == "" {
		profile.Name = name
	}
	s.mu.Lock()
	if s.remotePool != nil {
		if entry, ok := s.remotePool[name]; ok && entry.profile == profile {
			s.mu.Unlock()
			return entry.authority, entry.client, nil
		}
	}
	s.mu.Unlock()

	pending := authority.NewFilePendingStore(filepath.Join(s.options.Home, "pending", name))
	client, err := authority.NewHTTPClient(profile, pending, nil)
	if err != nil {
		return nil, nil, err
	}
	remote, err := authority.NewRemoteAuthority(client)
	if err != nil {
		client.CloseIdleConnections()
		return nil, nil, err
	}

	var replaced *authority.HTTPClient
	s.mu.Lock()
	if s.remotePool == nil {
		s.remotePool = map[string]*pooledRemote{}
	}
	if entry, ok := s.remotePool[name]; ok {
		if entry.profile == profile {
			s.mu.Unlock()
			client.CloseIdleConnections()
			return entry.authority, entry.client, nil
		}
		replaced = entry.client
	}
	s.remotePool[name] = &pooledRemote{profile: profile, client: client, authority: remote}
	s.mu.Unlock()
	if replaced != nil {
		replaced.CloseIdleConnections()
	}
	return remote, client, nil
}

func (s *Server) closeRemoteClients() {
	s.mu.Lock()
	seen := make(map[*authority.HTTPClient]struct{}, len(s.remotePool)+1)
	clients := make([]*authority.HTTPClient, 0, len(s.remotePool)+1)
	if s.remoteClient != nil {
		seen[s.remoteClient] = struct{}{}
		clients = append(clients, s.remoteClient)
	}
	for _, entry := range s.remotePool {
		if entry != nil && entry.client != nil {
			if _, ok := seen[entry.client]; !ok {
				seen[entry.client] = struct{}{}
				clients = append(clients, entry.client)
			}
		}
	}
	s.remotePool = map[string]*pooledRemote{}
	s.mu.Unlock()
	for _, client := range clients {
		client.CloseIdleConnections()
	}
}

func (s *Server) openAuthorityForHandle(ctx context.Context, ref string, h handle.Handle, write bool) (serviceBundle, error) {
	if h.SchemaVersion != handle.RemoteSchemaVersion {
		bundle, err := s.openNamedAuthority(ctx, config.LocalProfileName, nil, write)
		if err == nil && bundle.id != h.AuthorityID {
			bundle.Close()
			return serviceBundle{}, reason.New(reason.ReasonAuthorityMismatch, "lease authority does not match")
		}
		return bundle, err
	}
	s.mu.Lock()
	runtime := s.leases[ref]
	bound, hasBinding := s.bindings[ref]
	var boundName string
	var boundProfile *config.Profile
	if hasBinding {
		boundName = bound.profileName
		if bound.profile != nil {
			profile := *bound.profile
			boundProfile = &profile
		}
	}
	if runtime != nil {
		boundName = runtime.profileName
		if runtime.profile != nil {
			profile := *runtime.profile
			boundProfile = &profile
		}
	}
	s.mu.Unlock()
	if hasBinding || runtime != nil {
		if boundProfile != nil {
			if boundProfile.AuthorityID != h.AuthorityID || boundProfile.RestoreID != h.RestoreID {
				return serviceBundle{}, reason.New(reason.ReasonAuthorityMismatch, "lease authority profile changed")
			}
		}
		bundle, err := s.openNamedAuthority(ctx, boundName, boundProfile, write)
		if err == nil && bundle.id != h.AuthorityID {
			bundle.Close()
			return serviceBundle{}, reason.New(reason.ReasonAuthorityMismatch, "lease authority does not match")
		}
		return bundle, err
	}
	if name := h.AuthorityProfileName; name != "" {
		startupName := s.options.ProfileName
		if startupName == "" && s.profile != nil {
			startupName = s.profile.Name
		}
		if s.remote != nil && s.profile != nil && name == startupName {
			if s.profile.AuthorityID != h.AuthorityID || h.RestoreID != "" && s.profile.RestoreID != h.RestoreID {
				return serviceBundle{}, reason.New(reason.ReasonAuthorityMismatch, "lease authority profile changed")
			}
			profile := *s.profile
			return serviceBundle{authority: s.remote, id: s.profile.AuthorityID, remote: true, profile: &profile, profileName: name, client: s.remoteClient}, nil
		}
		bundle, err := s.openNamedAuthority(ctx, name, nil, write)
		if err != nil {
			return serviceBundle{}, err
		}
		if !bundle.remote || bundle.profile == nil || bundle.id != h.AuthorityID || h.RestoreID != "" && bundle.profile.RestoreID != h.RestoreID {
			bundle.Close()
			return serviceBundle{}, reason.New(reason.ReasonAuthorityMismatch, "lease authority profile changed")
		}
		return bundle, nil
	}
	var candidates []config.Profile
	if s.profile != nil && s.profile.AuthorityID == h.AuthorityID && (h.RestoreID == "" || s.profile.RestoreID == h.RestoreID) {
		candidates = append(candidates, *s.profile)
	}
	profiles, _, err := config.LoadProfiles(config.UserProfilePaths(os.Getenv))
	if err != nil {
		return serviceBundle{}, err
	}
	for _, profile := range profiles {
		if profile.AuthorityID == h.AuthorityID && (h.RestoreID == "" || profile.RestoreID == h.RestoreID) {
			duplicate := false
			for _, existing := range candidates {
				if existing == profile {
					duplicate = true
				}
			}
			if !duplicate {
				candidates = append(candidates, profile)
			}
		}
	}
	if len(candidates) != 1 {
		return serviceBundle{}, reason.New(reason.ReasonAuthorityMismatch, "lease authority profile cannot be uniquely resolved")
	}
	name := candidates[0].Name
	if name == "" {
		for key, profile := range profiles {
			if profile == candidates[0] {
				name = key
				break
			}
		}
	}
	bundle, err := s.openNamedAuthority(ctx, name, &candidates[0], write)
	if err == nil && bundle.id != h.AuthorityID {
		bundle.Close()
		return serviceBundle{}, reason.New(reason.ReasonAuthorityMismatch, "lease authority does not match")
	}
	return bundle, err
}

var toolOrder = []string{"key", "acquire", "status", "list", "heartbeat", "checkpoint", "verify", "watch", "events", "release", "instructions"}

const serverInstructions = "Worklease coordinates work claims. Claim with acquire, then pass the returned lease to status, heartbeat, checkpoint, verify, and release. After an uncertain outcome that returns a lease reference, retry acquire with only that lease. A definitive failure returns no reference; call acquire again. Read instructions with topic loop before starting work."

var toolDescriptions = map[string]string{
	"key":          "Resolve a path, or a provider, source, and item, to its canonical resource key. Read-only.",
	"acquire":      "Claim resources and return an opaque lease. Give resources, a path, or a provider, source, and item. Retry by reference only after an uncertain outcome that returns one, passing only the lease; a definitive failure returns no reference and requires a fresh acquire.",
	"status":       "Show the claim for a lease, or the current claims on resources. Read-only.",
	"list":         "List active claims, optionally for one resource. Read-only.",
	"heartbeat":    "Extend a lease before half its TTL has passed.",
	"checkpoint":   "Save local recovery data on a lease and extend it.",
	"verify":       "Confirm a lease still owns its claim, optionally for the given resources. Call before mutating work after any pause.",
	"watch":        "Wait up to timeout seconds for the next event after cursor, or until resources are free or change (until: free or change).",
	"events":       "Read the authority's event log from a cursor.",
	"release":      "Release a lease after saving progress in the provider.",
	"instructions": "Return Worklease guidance for a topic: setup, remote, server, loop, or safety. Read-only.",
}

func (s *Server) handle(ctx context.Context, req rpcRequest) (any, *rpcError) {
	if v := requestVersion(req); v != "" && v != ModernVersion && v != LegacyVersion {
		return nil, unsupportedVersion(v)
	}
	if req.Method == "initialize" {
		return s.initialize(req)
	}
	if (req.Method == "tools/list" || req.Method == "tools/call") && !s.legacy && requestVersion(req) == "" {
		return nil, unsupportedVersion("")
	}
	if req.Method == "server/discover" {
		return s.discover(), nil
	}
	if req.Method == "tools/list" {
		return map[string]any{"tools": s.tools()}, nil
	}
	if req.Method != "tools/call" {
		return nil, protocolError(-32601, "method not found", nil)
	}
	var p struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
		return nil, protocolError(-32602, "invalid tools/call parameters", nil)
	}
	if p.Arguments == nil {
		p.Arguments = map[string]any{}
	}
	if !contains(toolOrder, p.Name) {
		return nil, protocolError(-32601, "unknown tool", nil)
	}
	if err := validateArgs(p.Name, p.Arguments); err != nil {
		return toolFailure(s.guideError(err)), nil
	}
	value, err := s.callTool(ctx, p.Name, p.Arguments)
	if err != nil {
		return toolFailure(s.guideError(err)), nil
	}
	return toolSuccess(value), nil
}
func (s *Server) initialize(req rpcRequest) (any, *rpcError) {
	var p map[string]any
	_ = json.Unmarshal(req.Params, &p)
	version, _ := p["protocolVersion"].(string)
	if version == ModernVersion || requestVersion(req) == ModernVersion {
		s.modern = true
		return map[string]any{"protocolVersion": ModernVersion, "capabilities": map[string]any{"tools": map[string]any{"listChanged": false}}, "serverInfo": map[string]any{"name": "worklease", "version": "dev"}, "instructions": serverInstructions}, nil
	}
	if version != "" && version != LegacyVersion {
		return nil, unsupportedVersion(version)
	}
	s.mu.Lock()
	s.legacy = true
	s.legacyReady = make(chan struct{})
	s.mu.Unlock()
	return map[string]any{"protocolVersion": LegacyVersion, "capabilities": map[string]any{"tools": map[string]any{"listChanged": false}}, "serverInfo": map[string]any{"name": "worklease", "version": "dev"}, "instructions": serverInstructions}, nil
}
func requestVersion(req rpcRequest) string {
	var m map[string]any
	if json.Unmarshal(req.Meta, &m) == nil {
		if v, _ := m["protocolVersion"].(string); v != "" {
			return v
		}
	}
	var p map[string]any
	if json.Unmarshal(req.Params, &p) == nil {
		if v, _ := p["protocolVersion"].(string); v != "" {
			return v
		}
	}
	return ""
}
func unsupportedVersion(v string) *rpcError {
	return protocolError(-32602, "unsupported protocol version", map[string]any{"protocolVersion": v, "supportedVersions": []string{ModernVersion, LegacyVersion}})
}
func (s *Server) discover() map[string]any {
	return map[string]any{"protocolVersion": ModernVersion, "supportedVersions": []string{ModernVersion, LegacyVersion}, "capabilities": map[string]any{"tools": map[string]any{"listChanged": false}}, "serverInfo": map[string]any{"name": "worklease", "version": "dev"}}
}

func schema(required []string, props map[string]any) map[string]any {
	if required == nil {
		required = []string{}
	}
	return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false, "$schema": "https://json-schema.org/draft/2020-12/schema"}
}
func (s *Server) tools() []map[string]any {
	str := func() map[string]any { return map[string]any{"type": "string"} }
	resources := map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "minItems": 1, "maxItems": 32, "uniqueItems": true}
	defs := map[string]map[string]any{
		"key":          schema(nil, map[string]any{"provider": str(), "source": str(), "item": str(), "path": str(), "coordinationOnly": map[string]any{"type": "boolean"}}),
		"acquire":      schema(nil, map[string]any{"lease": str(), "resources": resources, "provider": str(), "source": str(), "item": str(), "path": str(), "ttl": map[string]any{"type": "number", "exclusiveMinimum": 0}, "wait": map[string]any{"type": "number", "minimum": 0, "maximum": 60}, "workKey": str(), "agentId": str(), "sessionId": str(), "coordinationOnly": map[string]any{"type": "boolean"}, "autoHeartbeat": map[string]any{"type": "boolean", "default": true}, "maxHold": map[string]any{"type": "number", "minimum": 60}}),
		"status":       schema(nil, map[string]any{"lease": str(), "resources": resources}),
		"list":         schema(nil, map[string]any{"resource": str()}),
		"heartbeat":    schema([]string{"lease"}, map[string]any{"lease": str(), "ttl": map[string]any{"type": "number", "exclusiveMinimum": 0}}),
		"checkpoint":   schema([]string{"lease", "data"}, map[string]any{"lease": str(), "data": map[string]any{"type": "object"}, "ttl": map[string]any{"type": "number", "exclusiveMinimum": 0}}),
		"verify":       schema([]string{"lease"}, map[string]any{"lease": str(), "resources": resources}),
		"watch":        schema(nil, map[string]any{"cursor": str(), "resources": resources, "until": str(), "timeout": map[string]any{"type": "number", "minimum": 0, "maximum": 60}}),
		"events":       schema(nil, map[string]any{"cursor": str(), "limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 1000}}),
		"release":      schema([]string{"lease"}, map[string]any{"lease": str(), "reason": str()}),
		"instructions": schema([]string{"topic"}, map[string]any{"topic": map[string]any{"type": "string", "enum": instructions.Topics()}}),
	}
	defs["key"]["oneOf"] = []any{map[string]any{"required": []string{"path"}}, map[string]any{"required": []string{"provider", "source", "item"}}}
	defs["acquire"]["oneOf"] = []any{map[string]any{"required": []string{"lease"}, "maxProperties": 1}, map[string]any{"required": []string{"resources"}}, map[string]any{"required": []string{"provider", "source", "item"}}, map[string]any{"required": []string{"path"}}}
	defs["status"]["oneOf"] = []any{map[string]any{"required": []string{"lease"}}, map[string]any{"required": []string{"resources"}}}
	defs["watch"]["oneOf"] = []any{map[string]any{"required": []string{"cursor"}}, map[string]any{"required": []string{"resources", "until"}}}
	order := append([]string(nil), toolOrder...)
	out := make([]map[string]any, 0, len(order))
	for _, name := range order {
		out = append(out, map[string]any{"name": name, "description": toolDescriptions[name], "inputSchema": defs[name]})
	}
	return out
}
func toolSuccess(v any) map[string]any {
	m := map[string]any{"ok": true}
	if x, ok := v.(map[string]any); ok {
		for k, v := range x {
			m[k] = v
		}
	} else {
		m["value"] = v
	}
	redacted := output.RedactPublic(m)
	return map[string]any{"content": []any{map[string]any{"type": "text", "text": jsonText(redacted)}}, "structuredContent": redacted}
}
func toolFailure(err error) map[string]any {
	f := output.Classify(err)
	m := map[string]any{"ok": false, "error": map[string]any{"reason": f.Reason, "exitCode": f.ExitCode, "message": f.Message, "details": f.Details}}
	result := toolSuccess(m)
	result["isError"] = true
	return result
}
func jsonText(v any) string { b, _ := json.Marshal(output.RedactPublic(v)); return string(b) }
func contains(a []string, v string) bool {
	for _, x := range a {
		if x == v {
			return true
		}
	}
	return false
}
func argString(a map[string]any, k string) (string, error) {
	if v, ok := a[k]; ok {
		if x, ok := v.(string); ok {
			return x, nil
		}
		return "", reason.Invalid(k + " must be a string")
	}
	return "", nil
}
func argBool(a map[string]any, k string, d bool) (bool, error) {
	if v, ok := a[k]; ok {
		if x, ok := v.(bool); ok {
			return x, nil
		}
		return false, reason.Invalid(k + " must be a boolean")
	}
	return d, nil
}
func argNumber(a map[string]any, k string, d float64) (float64, error) {
	if v, ok := a[k]; ok {
		switch x := v.(type) {
		case json.Number:
			f, e := x.Float64()
			return f, e
		case float64:
			return x, nil
		default:
			return 0, reason.Invalid(k + " must be a number")
		}
	}
	return d, nil
}
func opID() string {
	var b [16]byte
	if _, e := rand.Read(b[:]); e != nil {
		panic("secure random unavailable")
	}
	return hex.EncodeToString(b[:])
}

// Call invokes a tool without the transport, useful for embedders and lifecycle tests.
func (s *Server) Call(ctx context.Context, name string, a map[string]any) (map[string]any, error) {
	if a == nil {
		a = map[string]any{}
	}
	if err := validateArgs(name, a); err != nil {
		return toolFailure(s.guideError(err)), nil
	}
	v, err := s.callTool(ctx, name, a)
	if err != nil {
		return toolFailure(s.guideError(err)), nil
	}
	return toolSuccess(v), nil
}
func (s *Server) Close() {
	s.stopAllRenewals()
	s.closeRemoteClients()
}

func (s *Server) guideError(err error) error {
	classified := reason.As(err)
	if classified == nil || s.profile == nil {
		return err
	}
	profile := s.options.ProfileName
	if profile == "" {
		profile = s.profile.Name
	}
	switch classified.Reason {
	case reason.ReasonAuthenticationRequired:
		classified.With("profile", profile).With("action", "worklease enroll --profile "+profile+" --invite-file FILE")
	case reason.ReasonInstallationRevoked:
		classified.With("profile", profile).With("action", "request a new invite, then run worklease enroll --profile "+profile+" --invite-file FILE")
	}
	return err
}

func (s *Server) callTool(ctx context.Context, name string, a map[string]any) (any, error) {
	switch name {
	case "key":
		return s.key(a)
	case "acquire":
		return s.acquire(ctx, a, "")
	case "status":
		return s.status(ctx, a)
	case "list":
		return s.list(ctx, a)
	case "heartbeat":
		return s.mutation(ctx, a, "heartbeat")
	case "checkpoint":
		return s.mutation(ctx, a, "checkpoint")
	case "release":
		return s.mutation(ctx, a, "release")
	case "verify":
		return s.verify(ctx, a)
	case "events":
		return s.events(ctx, a)
	case "watch":
		return s.watch(ctx, a)
	case "instructions":
		return s.instructions(a)
	}
	return nil, reason.Invalid("unknown tool")
}

func validateArgs(name string, a map[string]any) error {
	allowed := map[string]map[string]bool{
		"key":     {"provider": true, "source": true, "item": true, "path": true, "coordinationOnly": true},
		"acquire": {"lease": true, "resources": true, "provider": true, "source": true, "item": true, "path": true, "ttl": true, "wait": true, "workKey": true, "agentId": true, "sessionId": true, "coordinationOnly": true, "autoHeartbeat": true, "maxHold": true},
		"status":  {"lease": true, "resources": true}, "list": {"resource": true},
		"heartbeat": {"lease": true, "ttl": true}, "checkpoint": {"lease": true, "data": true, "ttl": true}, "verify": {"lease": true, "resources": true},
		"watch": {"cursor": true, "resources": true, "until": true, "timeout": true}, "events": {"cursor": true, "limit": true}, "release": {"lease": true, "reason": true}, "instructions": {"topic": true},
	}
	if allowed[name] == nil {
		return reason.Invalid("unknown tool")
	}
	for k := range a {
		if !allowed[name][k] {
			return reason.Invalid("unknown argument: " + k)
		}
	}
	strings := []string{"provider", "source", "item", "path", "lease", "cursor", "until", "workKey", "agentId", "sessionId", "reason", "topic", "resource", "view"}
	for _, k := range strings {
		if _, ok := a[k]; ok {
			if _, ok := a[k].(string); !ok {
				return reason.Invalid(k + " must be a string")
			}
		}
	}
	for _, k := range []string{"coordinationOnly", "autoHeartbeat", "claim", "start", "allProjects"} {
		if _, ok := a[k]; ok {
			if _, ok := a[k].(bool); !ok {
				return reason.Invalid(k + " must be a boolean")
			}
		}
	}
	for _, k := range []string{"ttl", "wait", "timeout", "maxHold", "limit"} {
		if v, ok := a[k]; ok {
			if !validNumber(v, k == "limit") {
				return reason.Invalid(k + " must be a number")
			}
		}
	}
	for _, k := range []string{"resources"} {
		if v, ok := a[k]; ok {
			if _, err := stringList(v); err != nil {
				return err
			}
		}
	}
	if v, ok := a["data"]; ok {
		if _, ok := v.(map[string]any); !ok {
			return reason.Invalid("data must be an object")
		}
	}
	if name == "heartbeat" || name == "checkpoint" || name == "verify" || name == "release" {
		if _, ok := a["lease"].(string); !ok || a["lease"] == "" {
			return reason.Invalid("lease is required")
		}
	}
	if name == "instructions" {
		topic, _ := a["topic"].(string)
		if _, err := instructions.For(topic); err != nil {
			return reason.Invalid(err.Error())
		}
	}
	if name == "status" {
		_, leaseOK := a["lease"]
		_, resourcesOK := a["resources"]
		if leaseOK == resourcesOK {
			return reason.Invalid("status requires exactly one of lease or resources")
		}
	}
	if name == "key" {
		if err := exclusiveResourceMode(a, false); err != nil {
			return err
		}
	}
	if name == "acquire" {
		if ref, hasLease := a["lease"]; hasLease && ref != "" {
			if len(a) != 1 {
				return reason.New(reason.ReasonResourceInputConflict, "pending acquire replay accepts only the lease reference")
			}
		} else if err := exclusiveResourceMode(a, true); err != nil {
			return err
		}
	}
	if name == "watch" {
		_, cursorOK := a["cursor"]
		_, resourcesOK := a["resources"]
		_, untilOK := a["until"]
		if cursorOK == (resourcesOK || untilOK) || (!cursorOK && (!resourcesOK || !untilOK)) {
			return reason.Invalid("watch requires cursor or resources and until")
		}
	}
	if name == "events" {
		if v, ok := a["limit"]; ok && !validNumber(v, true) {
			return reason.Invalid("limit must be an integer")
		}
	}
	return nil
}

func validNumber(v any, integer bool) bool {
	var n float64
	switch x := v.(type) {
	case float64:
		n = x
	case json.Number:
		f, err := x.Float64()
		if err != nil {
			return false
		}
		n = f
	default:
		return false
	}
	return !math.IsNaN(n) && !math.IsInf(n, 0) && (!integer || math.Trunc(n) == n)
}

func exclusiveResourceMode(a map[string]any, acquire bool) error {
	_, direct := a["resources"]
	_, path := a["path"]
	_, p := a["provider"]
	_, src := a["source"]
	_, item := a["item"]
	triple := p || src || item
	modes := 0
	if direct {
		modes++
	}
	if path {
		modes++
	}
	if triple {
		modes++
	}
	if modes != 1 {
		return reason.Invalid("resource input modes are exclusive")
	}
	if path && triple {
		return reason.New(reason.ReasonResourceInputConflict, "resource input modes are exclusive")
	}
	if triple && (!p || !src || !item) {
		return reason.Invalid("provider input requires provider, source, and item")
	}
	_ = acquire
	return nil
}
func resourceInputs(a map[string]any) ([]string, error) {
	coordination, _ := a["coordinationOnly"].(bool)
	if v, ok := a["resources"]; ok {
		var arr []any
		switch x := v.(type) {
		case []any:
			arr = x
		case []string:
			for _, item := range x {
				arr = append(arr, item)
			}
		default:
		}
		if len(arr) == 0 || len(arr) > 32 {
			return nil, reason.Invalid("resources must contain 1 to 32 strings")
		}
		out := make([]string, len(arr))
		for i, x := range arr {
			var ok bool
			out[i], ok = x.(string)
			if !ok {
				return nil, reason.Invalid("resources must contain strings")
			}
			if _, e := resource.Direct(out[i], coordination); e != nil {
				return nil, e
			}
		}
		return out, nil
	}
	path, _ := a["path"].(string)
	p, _ := a["provider"].(string)
	src, _ := a["source"].(string)
	item, _ := a["item"].(string)
	if path != "" && (p != "" || src != "" || item != "") {
		return nil, reason.New(reason.ReasonResourceInputConflict, "resource input modes are exclusive")
	}
	if path == "" && (p == "" || src == "" || item == "") {
		return nil, reason.Invalid("resource input is required")
	}
	co, _ := a["coordinationOnly"].(bool)
	k, e := resource.Resolve(resource.Input{Provider: p, Source: src, Item: item, Path: path, CoordinationOnly: co})
	if e != nil {
		return nil, e
	}
	return []string{k.Resource}, nil
}
func (s *Server) key(a map[string]any) (any, error) {
	co, e := argBool(a, "coordinationOnly", false)
	if e != nil {
		return nil, e
	}
	var k resource.Key
	if raw, ok := a["path"]; ok {
		path, _ := raw.(string)
		k, e = resource.Resolve(resource.Input{Path: path, CoordinationOnly: co})
	} else if _, ok := a["resources"]; ok {
		return nil, reason.Invalid("resources are not valid for key")
	} else {
		k, e = resource.Resolve(resource.Input{Provider: valueString(a, "provider"), Source: valueString(a, "source"), Item: valueString(a, "item"), CoordinationOnly: co})
	}
	if e != nil {
		return nil, e
	}
	return map[string]any{"provider": k.Provider, "source": k.Source, "item": k.Item, "resource": k.Resource, "capability": k.Capability, "scope": k.Scope, "identityScope": k.IdentityScope, "localReplaceAllowed": k.LocalReplaceAllowed, "providerFencing": k.ProviderFencing, "genericExecutionGuarantee": "local-coordination"}, nil
}
func valueString(a map[string]any, key string) string { v, _ := a[key].(string); return v }
func (s *Server) handlePath(ref string) string {
	return filepath.Join(s.options.Home, "handles", "mcp-"+ref+".json")
}
func (s *Server) readLease(ctx context.Context, ref string, write bool) (handle.Handle, string, *handle.Lock, error) {
	if len(ref) != 32 {
		return handle.Handle{}, "", nil, reason.Invalid("lease reference is invalid")
	}
	if _, e := hex.DecodeString(ref); e != nil {
		return handle.Handle{}, "", nil, reason.Invalid("lease reference is invalid")
	}
	p := s.handlePath(ref)
	var lk *handle.Lock
	var e error
	if write {
		lk, e = handle.AcquireLock(ctx, p+".lock")
	} else {
		lk, e = handle.AcquireExistingLock(ctx, p+".lock")
	}
	if e != nil {
		return handle.Handle{}, p, nil, e
	}
	h, e := lk.Read(p)
	if e != nil {
		lk.Close()
		return handle.Handle{}, p, nil, reason.New(reason.ReasonInvalidToken, "lease reference is unavailable")
	}
	if h.AuthorityID != "" {
		return h, p, lk, nil
	}
	lk.Close()
	return handle.Handle{}, p, nil, reason.New(reason.ReasonHandleMalformed, "lease handle is malformed")
}
func (s *Server) deadline() time.Time { return time.Now().UTC().Add(24 * time.Hour) }

// acquire dispatches a new claim. A non-empty authorityID pins the claim to
// the authority a caller already validated against, before claim acquisition.
func (s *Server) acquire(ctx context.Context, a map[string]any, authorityID string) (any, error) {
	if ref, _ := argString(a, "lease"); ref != "" {
		return s.recoverAcquire(ctx, ref)
	}
	resources, e := resourceInputs(a)
	if e != nil {
		return nil, e
	}
	b, e := s.open(ctx, true)
	if e != nil {
		return nil, e
	}
	defer b.Close()
	return s.acquireWithBundle(ctx, a, authorityID, b, resources)
}

func (s *Server) acquireWithBundle(ctx context.Context, a map[string]any, authorityID string, b serviceBundle, resources []string) (any, error) {
	if authorityID != "" && b.id != authorityID {
		return nil, reason.New(reason.ReasonAuthorityMismatch, "authority changed before acquisition")
	}
	ttlv, e := argNumber(a, "ttl", s.options.TTL.Seconds())
	if e != nil || ttlv <= 0 || ttlv > 3600 {
		return nil, reason.Invalid("ttl must be between 1s and 1h")
	}
	wait, e := argNumber(a, "wait", 0)
	if e != nil || wait < 0 || wait > 60 {
		return nil, reason.Invalid("wait must be between 0 and 60s")
	}
	defaultHold := float64(4 * 3600)
	if b.remote {
		defaultHold = 3600
	}
	hold, e := argNumber(a, "maxHold", defaultHold)
	if e != nil || hold < 60 || hold > 24*3600 {
		return nil, reason.Invalid("maxHold must be between 1m and 24h")
	}
	if ttlv > hold {
		ttlv = hold
	}
	if ttlv < 1 {
		return nil, reason.Invalid("ttl must be at least 1s")
	}
	co, e := argBool(a, "coordinationOnly", false)
	if e != nil {
		return nil, e
	}
	auto, e := argBool(a, "autoHeartbeat", true)
	if e != nil {
		return nil, e
	}
	agent, _ := argString(a, "agentId")
	if agent == "" {
		agent = s.options.AgentID
	}
	if agent == "" {
		agent = "worklease-mcp"
	}
	session, e := argString(a, "sessionId")
	if e != nil {
		return nil, e
	}
	if session == "" {
		session = s.options.SessionID
	}
	work, _ := argString(a, "workKey")
	if work == "" {
		work = strings.Join(resources, ",")
	}
	ref := opID()
	claim := opID()
	path := s.handlePath(ref)
	if b.remote {
		return s.acquireRemote(ctx, b, ref, path, claim, resources, agent, session, work, ttlDuration(ttlv), time.Duration(wait*float64(time.Second)), time.Duration(hold*float64(time.Second)), co, auto)
	}
	// The reference is private until returned, but the handle lock is still
	// the contract boundary from pending write through dispatch and update.
	lk, e := handle.AcquireLock(ctx, path+".lock")
	if e != nil {
		return nil, e
	}
	defer lk.Close()
	deadline := s.deadline()
	holdUntil := time.Now().UTC().Add(time.Duration(hold * float64(time.Second)))
	inputs := map[string]any{"kind": "acquire", "authorityId": b.id, "claimId": claim, "resources": resources, "agentId": agent, "sessionId": session, "workKey": work, "ttl": time.Duration(ttlv * float64(time.Second)).Microseconds(), "wait": time.Duration(wait * float64(time.Second)).Microseconds(), "requestNotAfter": deadline.UnixMicro(), "holdUntil": holdUntil.UnixMicro(), "coordinationOnly": co, "localReplaceAllowed": !co}
	hash := hashValue(map[string]any{"kind": "acquire", "authorityId": b.id, "claimId": claim, "resources": resources, "agentId": agent, "sessionId": session, "workKey": work, "ttl": time.Duration(ttlv * float64(time.Second)).Microseconds(), "requestNotAfter": deadline.UnixMicro(), "holdUntil": holdUntil.UnixMicro(), "localReplaceAllowed": !co, "coordinationOnly": co})
	h := handle.Handle{SchemaVersion: 1, AuthorityID: b.id, ClaimID: claim, Token: randomToken(), Resources: resources, AgentID: agent, SessionID: session, LocalReplaceAllowed: !co, HoldUntil: holdUntil, AutoRenewOwner: func() string {
		if auto {
			return opID()
		}
		return ""
	}(), State: "pending", PendingRequest: &handle.PendingRequest{OperationID: claim, Kind: "acquire", AuthorityID: b.id, ClaimID: claim, RequestHash: hash, RequestNotAfter: deadline, Inputs: inputs}}
	if e = lk.Write(path, h); e != nil {
		return nil, e
	}
	s.bindAuthority(ref, b)
	g, e := b.authority.Acquire(ctx, lease.AcquireRequest{AuthorityID: b.id, ClaimID: claim, Token: h.Token, Resources: resources, AgentID: agent, SessionID: session, WorkKey: work, TTL: time.Duration(ttlv * float64(time.Second)), Wait: time.Duration(wait * float64(time.Second)), CoordinationOnly: co, LocalReplaceAllowed: !co, RequestNotAfter: deadline, HoldUntil: h.HoldUntil})
	if e != nil {
		if reason.DefinitiveNoCommit(e) {
			// A grant that provably never committed leaves no recoverable
			// state; retaining it would only accumulate orphan pending handles.
			_ = lk.Remove(path)
			s.forgetAuthority(ref)
			return nil, mutationError(e, claim, claim, path)
		}
		if x := reason.As(e); x != nil {
			x.With("lease", ref)
		}
		return nil, mutationError(e, claim, claim, path)
	}
	h.State = "ready"
	h.Revision = g.Revision
	h.ExpiresAt = g.ExpiresAt
	if auto {
		h.AutoRenewOwner = opID()
	}
	if h.ExpiresAt.After(h.HoldUntil) {
		h.ExpiresAt = h.HoldUntil
	}
	h.PendingRequest = nil
	if e = lk.Write(path, h); e != nil {
		return nil, reason.New(reason.ReasonHandleWriteFailed, "lease handle could not be updated").With("claimId", h.ClaimID).With("operationId", claim).With("pendingPath", path).With("commitState", "committed")
	}
	status := "disabled"
	if auto {
		status = "active"
		s.startRenewal(ref, ttlDuration(ttlv), h.HoldUntil, b)
	} else {
		status = "disabled"
	}
	return map[string]any{"lease": ref, "authorityId": g.AuthorityID, "handlePath": path, "claim": gClaim(g), "autoHeartbeat": status, "holdUntil": h.HoldUntil}, nil
}
func (s *Server) recoverAcquire(ctx context.Context, ref string) (any, error) {
	h, path, lk, err := s.readLease(ctx, ref, true)
	if err != nil {
		return nil, err
	}
	defer lk.Close()
	b, err := s.openAuthorityForHandle(ctx, ref, h, true)
	if err != nil {
		return nil, err
	}
	defer b.Close()
	if h.SchemaVersion == handle.RemoteSchemaVersion {
		_ = lk.Close()
		return s.recoverRemoteAcquire(ctx, ref, path, h, b)
	}
	if h.State != "pending" || h.PendingRequest == nil || h.PendingRequest.Kind != "acquire" {
		return nil, reason.New(reason.ReasonOperationRequestMismatch, "pending acquire request differs")
	}
	p := h.PendingRequest
	resources, ok := p.Inputs["resources"].([]any)
	var rs []string
	if ok {
		for _, v := range resources {
			x, good := v.(string)
			if !good {
				return nil, reason.Invalid("pending acquire resources are malformed")
			}
			rs = append(rs, x)
		}
	} else if raw, ok := p.Inputs["resources"].([]string); ok {
		rs = raw
	} else {
		return nil, reason.Invalid("pending acquire resources are malformed")
	}
	co, _ := p.Inputs["coordinationOnly"].(bool)
	local := !co
	holdUntil, legacyHash := pendingHoldUntil(p, h.HoldUntil)
	g, err := b.authority.Acquire(ctx, lease.AcquireRequest{AuthorityID: h.AuthorityID, ClaimID: h.ClaimID, Token: h.Token, Resources: rs, AgentID: h.AgentID, SessionID: h.SessionID, WorkKey: pendingString(p.Inputs, "workKey"), TTL: time.Duration(pendingInt(p.Inputs, "ttl")) * time.Microsecond, Wait: time.Duration(pendingInt(p.Inputs, "wait")) * time.Microsecond, CoordinationOnly: co, LocalReplaceAllowed: local, RequestNotAfter: p.RequestNotAfter, HoldUntil: holdUntil, LegacyRequestHash: legacyHash})
	if err != nil {
		if reason.DefinitiveNoCommit(err) {
			_ = lk.ClearPending(path, &h)
		}
		return nil, mutationError(err, h.ClaimID, p.OperationID, path)
	}
	h.State, h.PendingRequest = "ready", nil
	h.Revision, h.ExpiresAt = g.Revision, g.ExpiresAt
	if h.HoldUntil.IsZero() {
		h.HoldUntil = g.AcquiredAt.Add(4 * time.Hour)
	}
	if h.ExpiresAt.After(h.HoldUntil) {
		h.ExpiresAt = h.HoldUntil
	}
	if err := lk.Write(path, h); err != nil {
		return nil, reason.New(reason.ReasonHandleWriteFailed, "lease handle could not be updated").With("claimId", h.ClaimID).With("operationId", p.OperationID).With("commitState", "committed")
	}
	s.bindAuthority(ref, b)
	if h.AutoRenewOwner != "" {
		s.startRenewal(ref, time.Duration(pendingInt(p.Inputs, "ttl"))*time.Microsecond, h.HoldUntil, b)
	}
	status := "disabled"
	if h.AutoRenewOwner != "" {
		status = "active"
	}
	return map[string]any{"lease": ref, "authorityId": g.AuthorityID, "handlePath": path, "claim": gClaim(g), "autoHeartbeat": status, "holdUntil": h.HoldUntil}, nil
}

func (s *Server) acquireRemote(ctx context.Context, b serviceBundle, ref, path, claim string, resources []string, agent, session, work string, ttl, wait, maxHold time.Duration, coordinationOnly, auto bool) (any, error) {
	token := randomToken()
	if err := handle.EnsureOwnerPrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	s.bindAuthority(ref, b)
	autoOwner := ""
	if auto {
		autoOwner = opID()
	}
	request := lease.AcquireRequest{AuthorityID: b.id, ClaimID: claim, Token: token, Resources: resources, AgentID: agent, SessionID: session, WorkKey: work, TTL: ttl, MaxHold: maxHold, CoordinationOnly: coordinationOnly, HandlePath: path, AutoRenewOwner: autoOwner}
	waitUntil := time.Now().Add(wait)
	for {
		grant, err := b.authority.Acquire(ctx, request)
		if err == nil {
			holdUntil := grant.AcquiredAt.Add(maxHold)
			if err := s.finishRemoteAcquire(path, grant, holdUntil, auto); err != nil {
				return nil, reason.New(reason.ReasonHandleWriteFailed, "lease handle could not be updated").With("claimId", claim).With("operationId", claim).With("commitState", "committed")
			}
			status := "disabled"
			if auto {
				status = "active"
				s.startRenewal(ref, ttl, holdUntil, b)
			}
			return map[string]any{"lease": ref, "authorityId": grant.AuthorityID, "handlePath": path, "claim": gClaim(grant), "autoHeartbeat": status, "holdUntil": holdUntil}, nil
		}
		classified := reason.As(err)
		if wait == 0 || classified == nil || classified.Reason != reason.ReasonAlreadyClaimed || !time.Now().Before(waitUntil) {
			if reason.DefinitiveNoCommit(err) {
				_ = handle.Remove(path)
				s.forgetAuthority(ref)
			}
			if x := reason.As(err); x != nil && !reason.DefinitiveNoCommit(err) {
				x.With("lease", ref)
			}
			return nil, mutationError(err, claim, claim, path)
		}
		pending, readErr := handle.Read(path)
		if readErr != nil {
			return nil, readErr
		}
		if clearErr := handle.ClearPending(path, &pending); clearErr != nil {
			return nil, clearErr
		}
		remaining := time.Until(waitUntil)
		if remaining > 30*time.Second {
			remaining = 30 * time.Second
		}
		if _, watchErr := b.authority.Watch(ctx, watchpkg.Request{Resources: resources, Until: "free", Timeout: remaining}); watchErr != nil {
			return nil, watchErr
		}
	}
}

func (s *Server) finishRemoteAcquire(path string, grant lease.Grant, holdUntil time.Time, auto bool) error {
	lock, err := handle.AcquireLock(context.Background(), path+".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	h, err := lock.Read(path)
	if err != nil {
		return err
	}
	h.HoldUntil = holdUntil
	if h.ExpiresAt.After(holdUntil) {
		h.ExpiresAt = holdUntil
	}
	if auto && h.AutoRenewOwner == "" {
		h.AutoRenewOwner = opID()
	}
	return lock.Write(path, h)
}

func (s *Server) recoverRemoteAcquire(ctx context.Context, ref, path string, before handle.Handle, b serviceBundle) (any, error) {
	if before.State != "pending" || before.PendingRequest == nil || before.PendingRequest.Kind != "acquire" {
		return nil, reason.New(reason.ReasonOperationRequestMismatch, "pending acquire request differs")
	}
	if b.client == nil {
		return nil, reason.New(reason.ReasonAuthorityMismatch, "lease authority client is unavailable")
	}
	response, err := b.client.ReplayHandle(ctx, path)
	if err != nil {
		return nil, mutationError(err, before.ClaimID, before.PendingRequest.OperationID, path)
	}
	var grant lease.Grant
	if err := json.Unmarshal(response.Result, &grant); err != nil {
		return nil, reason.Invalid("remote acquire result is invalid")
	}
	var request struct {
		MaxHoldMicros int64 `json:"maxHoldMicros"`
		TTLMicros     int64 `json:"ttlMicros"`
	}
	_ = json.Unmarshal(before.PendingRequest.Request, &request)
	holdUntil := grant.AcquiredAt.Add(time.Duration(request.MaxHoldMicros) * time.Microsecond)
	auto := before.AutoRenewOwner != ""
	if err := s.finishRemoteAcquire(path, grant, holdUntil, auto); err != nil {
		return nil, err
	}
	s.bindAuthority(ref, b)
	status := "disabled"
	if auto {
		status = "active"
		s.startRenewal(ref, time.Duration(request.TTLMicros)*time.Microsecond, holdUntil, b)
	}
	return map[string]any{"lease": ref, "authorityId": grant.AuthorityID, "handlePath": path, "claim": gClaim(grant), "autoHeartbeat": status, "holdUntil": holdUntil}, nil
}

func randomToken() string {
	var b [32]byte
	if _, e := rand.Read(b[:]); e != nil {
		panic("secure random unavailable")
	}
	return hex.EncodeToString(b[:])
}
func ttlDuration(v float64) time.Duration { return time.Duration(v * float64(time.Second)) }
func gClaim(g lease.Grant) map[string]any {
	return map[string]any{"claimId": g.ClaimID, "resources": g.Resources, "agentId": g.AgentID, "sessionId": g.SessionID, "workKey": g.WorkKey, "revision": g.Revision, "acquiredAt": g.AcquiredAt, "expiresAt": g.ExpiresAt, "authorityId": g.AuthorityID, "guarantee": g.Guarantee, "localReplaceAllowed": g.LocalReplaceAllowed, "active": g.Active, "unknownOperations": g.UnknownOperations}
}
func hashValue(v any) string {
	b, _ := json.Marshal(v)
	out := sha256.Sum256(b)
	return hex.EncodeToString(out[:])
}

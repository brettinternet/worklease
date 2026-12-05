package mcp

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"github.com/brettinternet/worklease/internal/authority"
	"github.com/brettinternet/worklease/internal/config"
	"github.com/brettinternet/worklease/internal/instructions"
	"github.com/brettinternet/worklease/internal/output"
	"github.com/brettinternet/worklease/internal/reason"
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

package mcp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"github.com/brettinternet/worklease/internal/handle"
	"github.com/brettinternet/worklease/internal/lease"
	"github.com/brettinternet/worklease/internal/reason"
	watchpkg "github.com/brettinternet/worklease/internal/watch"
)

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

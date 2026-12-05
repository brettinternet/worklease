package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"os"
	"time"

	"github.com/brettinternet/worklease/internal/config"
	"github.com/brettinternet/worklease/internal/handle"
	"github.com/brettinternet/worklease/internal/lease"
	"github.com/brettinternet/worklease/internal/reason"
)

const (
	defaultRenewRetryBase = 200 * time.Millisecond
	defaultRenewRetryMax  = 5 * time.Second
)

type renewOutcome int

const (
	renewSucceeded renewOutcome = iota
	renewRetry
	renewStop
)

type authorityBinding struct {
	profileName string
	profile     *config.Profile
}

func (s *Server) bindAuthority(ref string, bundle serviceBundle) {
	binding := authorityBinding{profileName: bundle.profileName}
	if bundle.profile != nil {
		profile := *bundle.profile
		binding.profile = &profile
	}
	s.mu.Lock()
	s.bindings[ref] = binding
	s.mu.Unlock()
}

func (s *Server) forgetAuthority(ref string) {
	s.mu.Lock()
	delete(s.bindings, ref)
	s.mu.Unlock()
}

func (s *Server) startRenewal(ref string, ttl time.Duration, hold time.Time, binding ...serviceBundle) {
	ctx, cancel := context.WithCancel(context.Background())
	r := &runtimeLease{ref: ref, path: s.handlePath(ref), profileName: config.LocalProfileName, ttl: ttl, holdUntil: hold, ctx: ctx, cancel: cancel, stop: make(chan struct{}), done: make(chan struct{}), status: "active"}
	if len(binding) > 0 {
		r.profileName = binding[0].profileName
		if binding[0].profile != nil {
			profile := *binding[0].profile
			r.profile = &profile
		}
		s.bindAuthority(ref, binding[0])
	}
	s.mu.Lock()
	s.leases[ref] = r
	s.mu.Unlock()
	go s.renewLoop(r)
}
func stopRenewal(s *Server, ref string) {
	s.mu.Lock()
	r := s.leases[ref]
	if r != nil {
		r.status = "stopped"
		close(r.stop)
		delete(s.leases, ref)
	}
	s.mu.Unlock()
	if r != nil {
		<-r.done
	}
}

// renewLoop renews one lease this server acquired until its hold deadline,
// expiry, an ownership failure, release, or shutdown. Every exit path marks the
// runtime status stopped so tool results never report a dead renewer as active.
func (s *Server) renewLoop(r *runtimeLease) {
	defer close(r.done)
	defer s.markRenewalStopped(r)
	retryAttempt := 0
	for {
		h, err := handle.Read(r.path)
		if err != nil {
			return
		}
		deadline := r.holdUntil
		if h.ExpiresAt.Before(deadline) {
			deadline = h.ExpiresAt
		}
		bundle, err := s.openAuthorityForHandle(r.ctx, r.ref, h, false)
		if err != nil {
			if isDefinitiveRenewalStop(err) {
				return
			}
			if !s.waitRenewRetry(r, deadline, &retryAttempt) {
				return
			}
			continue
		}
		now := s.now()
		if bundle.remote {
			if bundle.client == nil {
				bundle.Close()
				return
			}
			if _, err := bundle.client.Metadata(r.ctx); err != nil {
				bundle.Close()
				if isDefinitiveRenewalStop(err) {
					return
				}
				if !s.waitRenewRetry(r, deadline, &retryAttempt) {
					return
				}
				continue
			}
			now, err = bundle.client.Clock().UpperBound()
			if err != nil {
				bundle.Close()
				if isDefinitiveRenewalStop(err) {
					return
				}
				if !s.waitRenewRetry(r, deadline, &retryAttempt) {
					return
				}
				continue
			}
		}
		bundle.Close()
		retryAttempt = 0
		if !r.holdUntil.After(now) || !h.ExpiresAt.After(now) {
			return
		}
		wait := h.ExpiresAt.Sub(now) / 2
		if !s.waitRenewDelay(r, wait) {
			return
		}
		s.mu.Lock()
		ttl := r.ttl
		s.mu.Unlock()
		if r.profile != nil {
			switch s.renewRemote(r, ttl) {
			case renewSucceeded:
				retryAttempt = 0
				continue
			case renewRetry:
				if !s.waitRenewRetry(r, deadline, &retryAttempt) {
					return
				}
				continue
			default:
				return
			}
		}
		if !r.holdUntil.After(s.now()) {
			return
		}
		remaining := r.holdUntil.Sub(s.now())
		if ttl > remaining {
			ttl = remaining
		}
		if ttl < time.Second {
			return
		}
		b, err := s.openAuthorityForHandle(r.ctx, r.ref, h, true)
		if err != nil {
			return
		}
		lk, err := handle.AcquireLock(r.ctx, r.path+".lock")
		if err != nil {
			b.Close()
			return
		}
		h, err = lk.Read(r.path)
		if err == nil && h.State == "pending" {
			lk.Close()
			b.Close()
			return
		}
		if err == nil && h.State == "ready" && h.HoldUntil.After(s.now()) {
			deadline := s.now().UTC().Add(24 * time.Hour)
			id := opID()
			inputs := map[string]any{"kind": "heartbeat", "authorityId": h.AuthorityID, "claimId": h.ClaimID, "ttl": ttl.Microseconds(), "requestNotAfter": deadline.UnixMicro(), "holdUntil": h.HoldUntil.UTC().UnixMicro()}
			h.State = "pending"
			h.PendingRequest = &handle.PendingRequest{OperationID: id, Kind: "heartbeat", AuthorityID: h.AuthorityID, ClaimID: h.ClaimID, RequestHash: hashValue(inputs), RequestNotAfter: deadline, Inputs: inputs}
			if err = lk.Write(r.path, h); err == nil {
				rec, callErr := b.authority.Heartbeat(r.ctx, lease.Credentials{AuthorityID: h.AuthorityID, ClaimID: h.ClaimID, Token: h.Token, Revision: h.Revision}, lease.Renew{OperationID: id, TTL: ttl, RequestNotAfter: deadline, HoldUntil: h.HoldUntil})
				if callErr == nil {
					h.State = "ready"
					h.PendingRequest = nil
					if rec.Revision > h.Revision {
						h.Revision = rec.Revision
					}
					if exp, ok := rec.Result["expiresAt"].(string); ok {
						h.ExpiresAt, _ = time.Parse(time.RFC3339Nano, exp)
					}
					if h.ExpiresAt.After(h.HoldUntil) {
						h.ExpiresAt = h.HoldUntil
					}
					if writeErr := lk.Write(r.path, h); writeErr != nil {
						lk.Close()
						b.Close()
						return
					}
				} else {
					// A definitive failure (expired, stale, rejected) leaves the
					// ready credential usable for explicit calls; an uncertain
					// one keeps the exact pending request for recovery. Either
					// way automatic renewal stops until the client intervenes.
					if reason.DefinitiveNoCommit(callErr) {
						_ = lk.ClearPending(r.path, &h)
					}
					lk.Close()
					b.Close()
					return
				}
			}
		}
		lk.Close()
		b.Close()
		if err != nil {
			return
		}
	}
}

func (s *Server) now() time.Time {
	if s.nowFunc != nil {
		return s.nowFunc()
	}
	return time.Now()
}

func (s *Server) renewRetryDelay(attempt int) time.Duration {
	base := s.renewRetryBase
	if base <= 0 {
		base = defaultRenewRetryBase
	}
	maxDelay := s.renewRetryMax
	if maxDelay <= 0 {
		maxDelay = defaultRenewRetryMax
	}
	if maxDelay < base {
		maxDelay = base
	}
	delay := base
	for i := 0; i < attempt && delay < maxDelay; i++ {
		if delay > maxDelay/2 {
			delay = maxDelay
			break
		}
		delay *= 2
	}
	half := delay / 2
	if half <= 0 {
		return delay
	}
	return half + time.Duration(rand.Int64N(int64(delay-half)+1))
}

func (s *Server) waitRenewDelay(r *runtimeLease, d time.Duration) bool {
	if d < time.Millisecond {
		d = time.Millisecond
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-r.stop:
		return false
	case <-r.ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (s *Server) waitRenewRetry(r *runtimeLease, deadline time.Time, attempt *int) bool {
	now := s.now()
	if !deadline.After(now) {
		return false
	}
	delay := s.renewRetryDelay(*attempt)
	*attempt++
	if remaining := deadline.Sub(now); delay > remaining {
		delay = remaining
	}
	if !s.waitRenewDelay(r, delay) {
		return false
	}
	return deadline.After(s.now())
}

func isDefinitiveRenewalStop(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, os.ErrNotExist) {
		return true
	}
	if reason.OwnershipRenewalFailure(err) {
		return true
	}
	if classified := reason.As(err); classified != nil {
		switch classified.Reason {
		case reason.ReasonConfigInvalid, reason.ReasonCredentialUnsafe, reason.ReasonCredentialMalformed, reason.ReasonInvalidArgument, reason.ReasonRecoveryRequired, reason.ReasonReplayExpired, reason.ReasonHandleMalformed, reason.ReasonHandleUnsafe:
			return true
		}
	}
	return false
}

func (s *Server) renewRemote(r *runtimeLease, ttl time.Duration) renewOutcome {
	if r.profile == nil {
		return renewStop
	}
	b, err := s.openNamedAuthority(r.ctx, r.profileName, r.profile, true)
	if err != nil {
		if isDefinitiveRenewalStop(err) {
			return renewStop
		}
		return renewRetry
	}
	defer b.Close()
	h, err := handle.Read(r.path)
	if err != nil {
		if isDefinitiveRenewalStop(err) {
			return renewStop
		}
		return renewRetry
	}
	if h.AuthorityID != b.id || h.RestoreID != b.profile.RestoreID {
		return renewStop
	}
	var receipt lease.Receipt
	if h.State != "ready" || h.PendingRequest != nil {
		if h.PendingRequest == nil || h.PendingRequest.Kind != "heartbeat" {
			return renewStop
		}
		resp, replayErr := b.client.ReplayHandle(r.ctx, r.path)
		if replayErr != nil {
			if reason.DefinitiveNoCommit(replayErr) {
				clearRemotePending(r.path)
			}
			if isDefinitiveRenewalStop(replayErr) {
				return renewStop
			}
			return renewRetry
		}
		if err := json.Unmarshal(resp.Result, &receipt); err != nil {
			return renewStop
		}
	} else {
		if _, err := b.client.Metadata(r.ctx); err != nil {
			if isDefinitiveRenewalStop(err) {
				return renewStop
			}
			return renewRetry
		}
		authorityNow, err := b.client.Clock().UpperBound()
		if err != nil {
			if isDefinitiveRenewalStop(err) {
				return renewStop
			}
			return renewRetry
		}
		if !h.HoldUntil.After(authorityNow) {
			return renewStop
		}
		remaining := h.HoldUntil.Sub(authorityNow)
		if ttl > remaining {
			ttl = remaining
		}
		if ttl < time.Second {
			return renewStop
		}
		id := opID()
		creds := lease.Credentials{AuthorityID: h.AuthorityID, ClaimID: h.ClaimID, Token: h.Token, Revision: h.Revision, HandlePath: r.path, CredentialPath: b.profile.Credential.Path}
		receipt, err = b.authority.Heartbeat(r.ctx, creds, lease.Renew{OperationID: id, TTL: ttl})
		if err != nil {
			if reason.DefinitiveNoCommit(err) {
				clearRemotePending(r.path)
			}
			if isDefinitiveRenewalStop(err) {
				return renewStop
			}
			return renewRetry
		}
	}
	lock, err := handle.AcquireLock(r.ctx, r.path+".lock")
	if err != nil {
		if isDefinitiveRenewalStop(err) {
			return renewStop
		}
		return renewRetry
	}
	defer lock.Close()
	current, err := lock.Read(r.path)
	if err != nil {
		if isDefinitiveRenewalStop(err) {
			return renewStop
		}
		return renewRetry
	}
	if receipt.Revision > current.Revision {
		current.Revision = receipt.Revision
	}
	if raw, ok := receipt.Result["expiresAt"].(string); ok {
		current.ExpiresAt, _ = time.Parse(time.RFC3339Nano, raw)
	}
	if current.ExpiresAt.After(current.HoldUntil) {
		current.ExpiresAt = current.HoldUntil
	}
	if err := lock.Write(r.path, current); err != nil {
		return renewStop
	}
	return renewSucceeded
}

func (s *Server) markRenewalStopped(r *runtimeLease) {
	s.mu.Lock()
	r.status = "stopped"
	s.mu.Unlock()
}

func (s *Server) stopAllRenewals() {
	s.mu.Lock()
	leases := make([]*runtimeLease, 0, len(s.leases))
	for _, r := range s.leases {
		r.status = "stopped"
		close(r.stop)
		r.cancel()
		leases = append(leases, r)
	}
	s.leases = map[string]*runtimeLease{}
	s.mu.Unlock()
	for _, r := range leases {
		<-r.done
	}
}

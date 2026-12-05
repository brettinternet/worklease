package cli

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"time"

	"github.com/brettinternet/worklease/internal/handle"
	"github.com/brettinternet/worklease/internal/lease"
	"github.com/brettinternet/worklease/internal/reason"
	urfave "github.com/urfave/cli/v3"
)

func statusActionReal(s *boundary) func(context.Context, *urfave.Command) error {
	return func(ctx context.Context, cmd *urfave.Command) error {
		claimID, resources := strings.TrimSpace(cmd.String("claim-id")), cmd.StringSlice("resource")
		selectedHandle := explicitHandlePath(cmd)
		if strings.TrimSpace(cmd.String("lease")) != "" || strings.TrimSpace(cmd.String("token-file")) != "" || cmd.IsSet("token-fd") || cmd.IsSet("revision") {
			return s.handle(cmd, reason.New(reason.ReasonCredentialSourceConflict, "status public selection cannot include private credentials"))
		}
		if claimID != "" && len(resources) > 0 {
			return s.handle(cmd, reason.New(reason.ReasonCredentialSourceConflict, "claim-id and resource status selection are exclusive"))
		}
		if selectedHandle != "" && (claimID != "" || len(resources) > 0) {
			return s.handle(cmd, reason.New(reason.ReasonCredentialSourceConflict, "handle and public status selection are exclusive"))
		}
		backend, err := authorityFor(ctx, cmd, false)
		if err != nil {
			return s.handle(cmd, err)
		}
		defer backend.Close()
		cfg := backend.Config
		if selectedHandle != "" || (claimID == "" && len(resources) == 0) {
			path := selectedHandle
			if path == "" {
				path, err = acquireHandlePath(ctx, cmd, cfg, backend.AuthorityID(), false)
				if err != nil {
					return s.handle(cmd, err)
				}
			}
			h, e := handle.Read(path)
			if e != nil {
				if isMissingHandle(e) {
					return s.handle(cmd, missingContextualClaim())
				}
				return s.handle(cmd, e)
			}
			if h.AuthorityID != backend.AuthorityID() {
				return s.handle(cmd, reason.New(reason.ReasonAuthorityMismatch, "handle authority does not match"))
			}
			claimID = h.ClaimID
		}
		if claimID == "" && len(resources) == 0 {
			return s.handle(cmd, reason.New(reason.ReasonClaimSelectionMissing, "status requires claim-id or resource selection"))
		}
		v, err := backend.API.Status(ctx, lease.Selector{ClaimID: claimID, Resources: resources})
		if err != nil {
			return s.handle(cmd, err)
		}
		return writeLeaseResult(s, cmd, "status", map[string]any{"claim": v.Claim, "claims": v.Claims, "resources": v.Resources})
	}
}

func listActionReal(s *boundary) func(context.Context, *urfave.Command) error {
	return func(ctx context.Context, cmd *urfave.Command) error {
		resources := cmd.StringSlice("resource")
		if len(resources) > 1 {
			return s.handle(cmd, reason.Invalid("list accepts at most one resource"))
		}
		filter := ""
		if len(resources) == 1 {
			filter = resources[0]
		}
		backend, err := authorityFor(ctx, cmd, false)
		if err != nil {
			return s.handle(cmd, err)
		}
		defer backend.Close()
		v, err := backend.API.List(ctx, filter, nil)
		if err != nil {
			return s.handle(cmd, err)
		}
		return writeLeaseResult(s, cmd, "list", map[string]any{"claims": v})
	}
}

func prepareMutationInputs(cmd *urfave.Command, c lease.Credentials, h *handle.Handle, hp string) (time.Time, string, error) {
	if h != nil && h.RecoveryRequest != nil {
		return time.Time{}, "", reason.New(reason.ReasonHandleInUse, "pending recovery requires reconciliation")
	}
	if pendingErr := pendingAcquireRecovery(h, hp); pendingErr != nil {
		return time.Time{}, "", pendingErr
	}
	deadline, err := requestDeadlineCLI(cmd)
	if err != nil {
		return time.Time{}, "", err
	}
	if h != nil && h.PendingRequest != nil && !cmd.IsSet("request-not-after") {
		deadline = h.PendingRequest.RequestNotAfter
	}
	var pending *handle.PendingRequest
	if h != nil {
		pending = h.PendingRequest
	}
	if h == nil && c.HandlePath == "" && strings.TrimSpace(cmd.String("operation-id")) == "" {
		return time.Time{}, "", reason.Invalid("stateless mutations require --operation-id")
	}
	op, err := operationID(cmd, pending)
	if err != nil {
		return time.Time{}, "", err
	}
	return deadline, op, nil
}

func heartbeatActionReal(s *boundary) func(context.Context, *urfave.Command) error {
	return func(ctx context.Context, cmd *urfave.Command) error {
		c, svc, st, lk, h, hp, err := credsCLI(ctx, cmd)
		if err != nil {
			return s.handle(cmd, err)
		}
		defer st.Close()
		defer func() {
			if lk != nil {
				lk.Close()
			}
		}()
		if h != nil && h.RecoveryRequest != nil {
			return s.handle(cmd, reason.New(reason.ReasonHandleInUse, "pending recovery requires reconciliation"))
		}
		if pendingErr := pendingAcquireRecovery(h, hp); pendingErr != nil {
			return s.handle(cmd, pendingErr)
		}
		deadline, err := requestDeadlineCLI(cmd)
		if err != nil {
			return s.handle(cmd, err)
		}
		if h != nil && h.PendingRequest != nil && !cmd.IsSet("request-not-after") {
			deadline = h.PendingRequest.RequestNotAfter
		}
		ttl, err := parseTTLFlag(cmd, svc.DefaultTTL())
		if err != nil {
			return s.handle(cmd, err)
		}
		var pending *handle.PendingRequest
		if h != nil {
			pending = h.PendingRequest
		}
		if h == nil && c.HandlePath == "" && strings.TrimSpace(cmd.String("operation-id")) == "" {
			return s.handle(cmd, reason.Invalid("stateless mutations require --operation-id"))
		}
		op, err := operationID(cmd, pending)
		if err != nil {
			return s.handle(cmd, err)
		}
		r, err := heartbeatHandle(ctx, svc, c, hp, h, lk, deadline, ttl, op)
		if err != nil {
			return s.handle(cmd, err)
		}
		return writeLeaseResult(s, cmd, "heartbeat", map[string]any{"receipt": r})
	}
}

// heartbeatClaim heartbeats a handle-backed claim directly without CLI flag parsing.
func heartbeatClaim(ctx context.Context, backend *authorityContext, handlePath string, ttl time.Duration) (lease.Receipt, error) {
	c, lk, h, err := openHandleForMutation(ctx, backend, handlePath)
	if err != nil {
		return lease.Receipt{}, err
	}
	if lk != nil {
		defer lk.Close()
	}
	if h.RecoveryRequest != nil {
		return lease.Receipt{}, reason.New(reason.ReasonHandleInUse, "pending recovery requires reconciliation")
	}
	if pendingErr := pendingAcquireRecovery(h, handlePath); pendingErr != nil {
		return lease.Receipt{}, pendingErr
	}
	deadline := defaultRequestDeadline(backend.Remote)
	if h.PendingRequest != nil {
		deadline = h.PendingRequest.RequestNotAfter
	}
	if ttl == 0 {
		ttl = backend.API.DefaultTTL()
	}
	if ttl < time.Second || ttl > time.Hour {
		return lease.Receipt{}, reason.Invalid("ttl must be between 1s and 1h")
	}
	op, err := resolveOperationID("", h.PendingRequest)
	if err != nil {
		return lease.Receipt{}, err
	}
	return heartbeatHandle(ctx, backend.API, c, handlePath, h, lk, deadline, ttl, op)
}

// heartbeatHandle is the handle-backed lifecycle core shared by CLI and Claims.
// The caller owns any local handle lock and selects the request deadline and ID.
func heartbeatHandle(ctx context.Context, svc commandAuthority, c lease.Credentials, hp string, h *handle.Handle, lk *handle.Lock, deadline time.Time, ttl time.Duration, op string) (lease.Receipt, error) {
	inputs := map[string]any{"kind": "heartbeat", "authorityId": c.AuthorityID, "claimId": c.ClaimID, "ttl": ttl.Microseconds(), "requestNotAfter": deadline.UTC().UnixMicro()}
	if h != nil {
		bindPendingHold(inputs, h.PendingRequest)
	}
	if r, recovering, err := recoverPendingMutation(ctx, svc, c, hp, h, "heartbeat", requestHashCLI(inputs), lk); recovering {
		if err != nil {
			return lease.Receipt{}, err
		}
		if err := finishHandleMutation(hp, h, r, lk); err != nil {
			return lease.Receipt{}, committedHandleFailure(err, r, hp, c.ClaimID, r.OperationID)
		}
		return r, nil
	}
	if err := beginHandleMutation(hp, h, "heartbeat", op, deadline, inputs, lk); err != nil {
		return lease.Receipt{}, err
	}
	r, err := svc.Heartbeat(ctx, c, lease.Renew{OperationID: op, TTL: ttl, RequestNotAfter: deadline})
	if err != nil {
		if isDefinitiveNoCommit(err) {
			clearPending(hp, h, lk)
		}
		return lease.Receipt{}, mutationFailure(err, c.ClaimID, op, hp)
	}
	if err := finishHandleMutation(hp, h, r, lk); err != nil {
		return lease.Receipt{}, committedHandleFailure(err, r, hp, c.ClaimID, op)
	}
	return r, nil
}

func checkpointActionReal(s *boundary) func(context.Context, *urfave.Command) error {
	return func(ctx context.Context, cmd *urfave.Command) error {
		c, svc, st, lk, h, hp, err := credsCLI(ctx, cmd)
		if err != nil {
			return s.handle(cmd, err)
		}
		defer st.Close()
		defer func() {
			if lk != nil {
				lk.Close()
			}
		}()
		if h != nil && h.RecoveryRequest != nil {
			return s.handle(cmd, reason.New(reason.ReasonHandleInUse, "pending recovery requires reconciliation"))
		}
		if pendingErr := pendingAcquireRecovery(h, hp); pendingErr != nil {
			return s.handle(cmd, pendingErr)
		}
		if !cmd.IsSet("data") && !cmd.IsSet("data-file") {
			return s.handle(cmd, reason.Invalid("checkpoint requires --data JSON or --data-file FILE; for example: worklease checkpoint --data '{\"phase\":\"tests\"}'"))
		}
		data := []byte(cmd.String("data"))
		if p := cmd.String("data-file"); p != "" {
			data, err = os.ReadFile(p)
			if err != nil {
				return s.handle(cmd, reason.New(reason.ReasonInvalidArgument, "checkpoint data file cannot be read"))
			}
		}
		data, normalizeErr := lease.NormalizeCheckpoint(data)
		if normalizeErr != nil || len(data) == 0 || len(data) > 8*1024 || strings.Contains(string(data), c.Token) {
			return s.handle(cmd, reason.Invalid("checkpoint must be canonical JSON no larger than 8 KiB"))
		}
		deadline, err := requestDeadlineCLI(cmd)
		if err != nil {
			return s.handle(cmd, err)
		}
		if h != nil && h.PendingRequest != nil && !cmd.IsSet("request-not-after") {
			deadline = h.PendingRequest.RequestNotAfter
		}
		ttl, err := parseTTLFlag(cmd, svc.DefaultTTL())
		if err != nil {
			return s.handle(cmd, err)
		}
		var pending *handle.PendingRequest
		if h != nil {
			pending = h.PendingRequest
		}
		if h == nil && c.HandlePath == "" && strings.TrimSpace(cmd.String("operation-id")) == "" {
			return s.handle(cmd, reason.Invalid("stateless mutations require --operation-id"))
		}
		op, err := operationID(cmd, pending)
		if err != nil {
			return s.handle(cmd, err)
		}
		inputs := map[string]any{"kind": "checkpoint", "authorityId": c.AuthorityID, "claimId": c.ClaimID, "ttl": ttl.Microseconds(), "checkpoint": json.RawMessage(data), "requestNotAfter": deadline.UTC().UnixMicro()}
		hold := time.Time{}
		bindPendingHold(inputs, pending)
		if r, recovering, e := recoverPendingMutation(ctx, svc, c, hp, h, "checkpoint", requestHashCLI(inputs), lk); recovering {
			if e != nil {
				return s.handle(cmd, e)
			}
			if e = finishHandleMutation(hp, h, r, lk); e != nil {
				return s.handle(cmd, committedHandleFailure(e, r, hp, c.ClaimID, r.OperationID))
			}
			return writeLeaseResult(s, cmd, "checkpoint", map[string]any{"receipt": r, "checkpointBytes": len(data)})
		}
		if err := beginHandleMutation(hp, h, "checkpoint", op, deadline, inputs, lk); err != nil {
			return s.handle(cmd, err)
		}
		r, err := svc.Checkpoint(ctx, c, lease.CheckpointRequest{OperationID: op, TTL: ttl, Data: data, RequestNotAfter: deadline, HoldUntil: hold})
		if err != nil {
			if isDefinitiveNoCommit(err) {
				clearPending(hp, h, lk)
			}
			return s.handle(cmd, mutationFailure(err, c.ClaimID, op, hp))
		}
		if err := finishHandleMutation(hp, h, r, lk); err != nil {
			return s.handle(cmd, committedHandleFailure(err, r, hp, c.ClaimID, op))
		}
		return writeLeaseResult(s, cmd, "checkpoint", map[string]any{"receipt": r, "checkpointBytes": len(data)})
	}
}

func releaseActionReal(s *boundary) func(context.Context, *urfave.Command) error {
	return func(ctx context.Context, cmd *urfave.Command) error {
		expected := cmd.String("if-claim-id")
		if cmd.IsSet("if-claim-id") && !validHexID(expected) {
			return s.handle(cmd, reason.Invalid("if-claim-id must be 32 lowercase hex characters"))
		}
		c, svc, st, lk, h, hp, err := credsCLI(ctx, cmd)
		if err != nil {
			return s.handle(cmd, err)
		}
		defer st.Close()
		defer func() {
			if lk != nil {
				lk.Close()
			}
		}()
		// Local selection holds the handle lock until release completes. Remote
		// mutations carry these exact credentials and validate retained handles.
		// Never reselect a mutable contextual handle after checking this guard.
		if expected != "" && c.ClaimID != expected {
			return s.handle(cmd, reason.New(reason.ReasonStaleClaim, "selected claim differs from if-claim-id"))
		}
		deadline, op, err := prepareMutationInputs(cmd, c, h, hp)
		if err != nil {
			return s.handle(cmd, err)
		}
		reasonText := strings.TrimSpace(cmd.String("reason"))
		if reasonText == "" {
			reasonText = "released"
		}
		if err := validatePublicCLI("release reason", reasonText, 1024, true); err != nil || strings.Contains(reasonText, c.Token) {
			if err == nil {
				err = reason.Invalid("release reason is invalid")
			}
			return s.handle(cmd, err)
		}
		r, err := releaseHandle(ctx, svc, c, hp, h, lk, deadline, reasonText, op)
		if err != nil {
			return s.handle(cmd, err)
		}
		return writeLeaseResult(s, cmd, "release", map[string]any{"receipt": r})
	}
}

// releaseClaim releases a handle-backed claim directly without CLI flag parsing.
func releaseClaim(ctx context.Context, backend *authorityContext, handlePath, reasonText string) (lease.Receipt, error) {
	c, lk, h, err := openHandleForMutation(ctx, backend, handlePath)
	if err != nil {
		return lease.Receipt{}, err
	}
	if lk != nil {
		defer lk.Close()
	}
	if h.RecoveryRequest != nil {
		return lease.Receipt{}, reason.New(reason.ReasonHandleInUse, "pending recovery requires reconciliation")
	}
	if pendingErr := pendingAcquireRecovery(h, handlePath); pendingErr != nil {
		return lease.Receipt{}, pendingErr
	}
	deadline := defaultRequestDeadline(backend.Remote)
	if h.PendingRequest != nil {
		deadline = h.PendingRequest.RequestNotAfter
	}
	reasonText = strings.TrimSpace(reasonText)
	if reasonText == "" {
		reasonText = "released"
	}
	if err := validatePublicCLI("release reason", reasonText, 1024, true); err != nil || strings.Contains(reasonText, c.Token) {
		if err == nil {
			err = reason.Invalid("release reason is invalid")
		}
		return lease.Receipt{}, err
	}
	op, err := resolveOperationID("", h.PendingRequest)
	if err != nil {
		return lease.Receipt{}, err
	}
	return releaseHandle(ctx, backend.API, c, handlePath, h, lk, deadline, reasonText, op)
}

func releaseHandle(ctx context.Context, svc commandAuthority, c lease.Credentials, hp string, h *handle.Handle, lk *handle.Lock, deadline time.Time, reasonText, op string) (lease.Receipt, error) {
	inputs := map[string]any{"kind": "release", "authorityId": c.AuthorityID, "claimId": c.ClaimID, "reason": reasonText, "requestNotAfter": deadline.UTC().UnixMicro()}
	if r, recovering, err := recoverPendingMutation(ctx, svc, c, hp, h, "release", requestHashCLI(inputs), lk); recovering {
		if err != nil {
			return lease.Receipt{}, err
		}
		if h != nil {
			if err := removeMutatedHandle(hp, lk); err != nil {
				return lease.Receipt{}, committedHandleFailure(err, r, hp, c.ClaimID, r.OperationID)
			}
		}
		return r, nil
	}
	if err := beginHandleMutation(hp, h, "release", op, deadline, inputs, lk); err != nil {
		return lease.Receipt{}, err
	}
	r, err := svc.Release(ctx, c, lease.ReleaseRequest{OperationID: op, Reason: reasonText, RequestNotAfter: deadline})
	if err != nil {
		if isDefinitiveNoCommit(err) {
			clearPending(hp, h, lk)
		}
		return lease.Receipt{}, mutationFailure(err, c.ClaimID, op, hp)
	}
	if h != nil {
		if err := removeMutatedHandle(hp, lk); err != nil {
			return lease.Receipt{}, committedHandleFailure(err, r, hp, c.ClaimID, op)
		}
	}
	return r, nil
}

// verifyClaim verifies a handle-backed claim directly without CLI flag parsing.
func verifyClaim(ctx context.Context, backend *authorityContext, handlePath string, expected []string) (lease.Verification, error) {
	h, err := handle.Read(handlePath)
	if err != nil {
		if isMissingHandle(err) {
			return lease.Verification{}, missingContextualClaim()
		}
		return lease.Verification{}, err
	}
	if h.AuthorityID != backend.AuthorityID() {
		return lease.Verification{}, reason.New(reason.ReasonAuthorityMismatch, "handle authority does not match")
	}
	if h.PendingRequest != nil {
		return lease.Verification{}, reason.New(reason.ReasonVerifyFailed, "pending request is not ready").With("cause", "unknown-outcome-pending")
	}
	creds := lease.Credentials{AuthorityID: backend.AuthorityID(), ClaimID: h.ClaimID, Token: h.Token, Revision: h.Revision, HandlePath: handlePath}
	if backend.Profile != nil {
		creds.CredentialPath = backend.Profile.Credential.Path
	}
	return backend.API.Verify(ctx, creds, expected)
}

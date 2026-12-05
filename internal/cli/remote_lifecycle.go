package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/brettinternet/worklease/internal/authority"
	"github.com/brettinternet/worklease/internal/handle"
	"github.com/brettinternet/worklease/internal/lease"
	"github.com/brettinternet/worklease/internal/reason"
	watchpkg "github.com/brettinternet/worklease/internal/watch"
	urfave "github.com/urfave/cli/v3"
)

func remoteTransfer(ctx context.Context, s *boundary, cmd *urfave.Command, backend *authorityContext, successorPath string, deadline time.Time) error {
	if strings.TrimSpace(cmd.String("claim-id")) != "" || strings.TrimSpace(cmd.String("token-file")) != "" || cmd.IsSet("token-fd") || cmd.IsSet("revision") {
		return s.handle(cmd, reason.Invalid("remote transfer requires a named predecessor handle"))
	}
	predecessorPath, err := acquireHandlePath(ctx, cmd, backend.Config, backend.AuthorityID(), true)
	if err != nil {
		return s.handle(cmd, err)
	}
	if predecessorPath == successorPath {
		return s.handle(cmd, reason.Invalid("successor handle must differ from predecessor"))
	}
	h, err := handle.Read(predecessorPath)
	if err != nil {
		return s.handle(cmd, err)
	}
	if h.AuthorityID != backend.AuthorityID() {
		return s.handle(cmd, reason.New(reason.ReasonAuthorityMismatch, "handle authority does not match"))
	}
	if pendingErr := pendingAcquireRecovery(&h, predecessorPath); pendingErr != nil {
		return s.handle(cmd, pendingErr)
	}
	toAgent, toSession := strings.TrimSpace(cmd.String("to-agent")), strings.TrimSpace(cmd.String("to-session"))
	if toAgent == "" || toSession == "" {
		return s.handle(cmd, reason.Invalid("successor identity is required"))
	}
	ttl := cmd.Duration("ttl")
	if ttl == 0 {
		ttl = backend.Config.TTL
	}
	request := lease.TransferRequest{OperationID: strings.TrimSpace(cmd.String("operation-id")), SuccessorHandlePath: successorPath, ToAgent: toAgent, ToSession: toSession, ToWorkKey: strings.TrimSpace(cmd.String("to-work-key")), TTL: ttl, RequestNotAfter: deadline}
	if request.ToWorkKey == "" {
		request.ToWorkKey = strings.Join(h.Resources, ",")
	}
	if h.PendingRequest != nil {
		if h.PendingRequest.Kind != "transfer" {
			return s.handle(cmd, reason.New(reason.ReasonHandleInUse, "pending request requires recovery"))
		}
		var saved struct {
			OperationID, SuccessorClaimID, ToAgent, ToSession, ToWorkKey string
			TTLMicros                                                    int64
		}
		if json.Unmarshal(h.PendingRequest.Request, &saved) != nil {
			return s.handle(cmd, reason.New(reason.ReasonOperationRequestMismatch, "pending transfer request is invalid"))
		}
		request.OperationID, request.SuccessorClaimID = saved.OperationID, saved.SuccessorClaimID
		request.SuccessorToken = h.PendingRequest.SuccessorToken
		request.ToAgent, request.ToSession, request.ToWorkKey = saved.ToAgent, saved.ToSession, saved.ToWorkKey
		request.TTL, request.RequestNotAfter = time.Duration(saved.TTLMicros)*time.Microsecond, h.PendingRequest.RequestNotAfter
	} else {
		if request.OperationID == "" {
			request.OperationID = randomHex(16)
		}
		request.SuccessorClaimID, request.SuccessorToken = randomHex(16), randomHex(32)
	}
	creds := lease.Credentials{AuthorityID: backend.AuthorityID(), ClaimID: h.ClaimID, Token: h.Token, Revision: h.Revision, HandlePath: predecessorPath, CredentialPath: backend.Profile.Credential.Path}
	request.SuccessorCredentialPath = backend.Profile.Credential.Path
	grant, err := backend.API.Transfer(ctx, creds, request)
	if err != nil {
		return s.handle(cmd, mutationFailure(err, h.ClaimID, request.OperationID, predecessorPath))
	}
	return writeLeaseResult(s, cmd, "transfer", transferFields(grant, successorPath))
}

func validateRemoteMaxHoldFlag(cmd *urfave.Command) (time.Duration, bool, error) {
	if !cmd.IsSet("max-hold") {
		return 0, false, nil
	}
	maxHold := cmd.Duration("max-hold")
	if maxHold < time.Second || maxHold > 24*time.Hour {
		return 0, false, reason.Invalid("max-hold must be between 1s and 24h")
	}
	return maxHold, true, nil
}

func resolveRemoteMaxHold(ctx context.Context, client *authority.HTTPClient, explicit time.Duration, set bool) (time.Duration, error) {
	resp, err := client.Metadata(ctx)
	if err != nil {
		return 0, err
	}
	if resp.Metadata != nil && resp.Metadata.MaxHoldMicros != nil {
		advertised := time.Duration(*resp.Metadata.MaxHoldMicros) * time.Microsecond
		if set {
			if explicit > advertised {
				return 0, reason.Invalid(fmt.Sprintf("requested max-hold %s exceeds remote authority maxHold %s", explicit, advertised))
			}
			return explicit, nil
		}
		return advertised, nil
	}
	if set {
		return explicit, nil
	}
	return time.Hour, nil
}

// replayPendingRemoteAcquire recovers the exact retained acquire request. When
// the caller also supplied acquisition inputs, they must match the retained
// selection and maxHold: recovery replays the original request and never
// substitutes a different one.
func replayPendingRemoteAcquire(ctx context.Context, s *boundary, cmd *urfave.Command, backend *authorityContext, path string, resources []string) (bool, error) {
	existing, err := handle.Read(path)
	if err != nil || existing.PendingRequest == nil {
		return false, nil
	}
	if existing.AuthorityID != backend.AuthorityID() {
		return true, s.handle(cmd, reason.New(reason.ReasonAuthorityMismatch, "handle authority does not match"))
	}
	if existing.RecoveryRequest != nil {
		return true, s.handle(cmd, reason.New(reason.ReasonHandleInUse, "pending recovery requires reconciliation"))
	}
	if existing.PendingRequest.Kind != "acquire" {
		return true, s.handle(cmd, reason.New(reason.ReasonHandleInUse, "pending request requires recovery"))
	}
	maxHold, maxHoldSet, maxHoldErr := validateRemoteMaxHoldFlag(cmd)
	if maxHoldErr != nil {
		return true, s.handle(cmd, maxHoldErr)
	}
	if len(resources) > 0 || maxHoldSet {
		// A fresh acquire for another session must not adopt this handle's request.
		if len(resources) > 0 && backend.Config.SessionID != "" && backend.Config.SessionID != existing.SessionID {
			return true, s.handle(cmd, pendingAcquireRecovery(&existing, path))
		}
		var retained struct {
			Resources     []string `json:"resources"`
			MaxHoldMicros int64    `json:"maxHoldMicros"`
		}
		if json.Unmarshal(existing.PendingRequest.Request, &retained) != nil {
			return true, s.handle(cmd, reason.New(reason.ReasonOperationRequestMismatch, "pending acquire request is invalid"))
		}
		if len(resources) > 0 && !sameResourceSelection(retained.Resources, resources) {
			return true, s.handle(cmd, pendingAcquireRecovery(&existing, path))
		}
		if maxHoldSet && maxHold.Microseconds() != retained.MaxHoldMicros {
			return true, s.handle(cmd, pendingAcquireRecovery(&existing, path))
		}
	}
	response, replayErr := backend.HTTP.ReplayHandle(ctx, path)
	if replayErr != nil {
		return true, s.handle(cmd, mutationFailure(replayErr, existing.ClaimID, existing.PendingRequest.OperationID, path))
	}
	var grant lease.Grant
	if err := json.Unmarshal(response.Result, &grant); err != nil {
		return true, s.handle(cmd, reason.New(reason.ReasonUnknownOutcome, "remote mutation result could not be validated").With("commitState", "unknown"))
	}
	return true, writeLeaseResult(s, cmd, "acquire", acquireFields(grant))
}

func remoteAcquire(ctx context.Context, s *boundary, cmd *urfave.Command, backend *authorityContext, resources []string, localReplaceAllowed bool) error {
	if cmd.IsSet("poll-interval") {
		return s.handle(cmd, reason.Invalid("poll-interval is local-only"))
	}
	wait := cmd.Duration("wait")
	if wait < 0 || wait > time.Hour {
		return s.handle(cmd, reason.Invalid("wait must be between 0 and 1h"))
	}
	cfg := backend.Config
	ttl := cmd.Duration("ttl")
	if ttl == 0 {
		ttl = cfg.TTL
	}
	if ttl < time.Second || ttl > time.Hour {
		return s.handle(cmd, reason.Invalid("ttl must be between 1s and 1h"))
	}
	maxHoldFlag, maxHoldSet, err := validateRemoteMaxHoldFlag(cmd)
	if err != nil {
		return s.handle(cmd, err)
	}
	deadline, err := requestDeadlineCLI(cmd)
	if err != nil {
		return s.handle(cmd, err)
	}
	workKey := strings.TrimSpace(cmd.String("work-key"))
	if workKey == "" {
		workKey = strings.Join(resources, ",")
	}
	request := lease.AcquireRequest{AuthorityID: backend.AuthorityID(), Resources: resources, AgentID: cfg.AgentID, SessionID: cfg.SessionID, WorkKey: workKey, TTL: ttl, CoordinationOnly: cmd.Bool("coordination-only"), LocalReplaceAllowed: localReplaceAllowed, RequestNotAfter: deadline}
	if cmd.Bool("no-handle") {
		if strings.TrimSpace(cmd.String("claim-id")) == "" || strings.TrimSpace(cfg.SessionID) == "" {
			return s.handle(cmd, reason.Invalid("stateless acquire requires --claim-id and --session"))
		}
		token, err := tokenFromCommand(cmd, "token-file", "token-fd")
		if err != nil {
			return s.handle(cmd, err)
		}
		request.ClaimID, request.Token = cmd.String("claim-id"), token
	} else {
		if strings.TrimSpace(cmd.String("claim-id")) != "" || strings.TrimSpace(cmd.String("token-file")) != "" || cmd.IsSet("token-fd") {
			return s.handle(cmd, reason.New(reason.ReasonCredentialSourceConflict, "explicit credentials require --no-handle"))
		}
		path, err := acquireHandlePath(ctx, cmd, cfg, backend.AuthorityID(), true)
		if err != nil {
			return s.handle(cmd, err)
		}
		request.HandlePath = path
		existing, readErr := handle.Read(path)
		if readErr == nil {
			if existing.AuthorityID != backend.AuthorityID() {
				return s.handle(cmd, reason.New(reason.ReasonAuthorityMismatch, "handle authority does not match"))
			}
			if existing.RecoveryRequest != nil {
				return s.handle(cmd, reason.New(reason.ReasonHandleInUse, "pending recovery requires reconciliation"))
			}
			if replayed, replayErr := replayPendingRemoteAcquire(ctx, s, cmd, backend, path, resources); replayed {
				return replayErr
			}
			if existing.State != "ready" {
				return s.handle(cmd, reason.New(reason.ReasonHandleInUse, "handle is not ready"))
			}
			current, statusErr := backend.API.Status(ctx, lease.Selector{ClaimID: existing.ClaimID})
			if statusErr != nil {
				return s.handle(cmd, statusErr)
			}
			if len(current.Claims) != 0 || len(current.Resources) != 0 || current.Claim != nil && current.Claim.ClaimID != existing.ClaimID {
				return s.handle(cmd, reason.Invalid("remote status does not match claim"))
			}
			if current.Claim != nil && current.Claim.Active {
				return s.handle(cmd, reason.New(reason.ReasonHandleInUse, "active handle is in use"))
			}
			request.PreviousClaimID, request.PreviousToken = existing.ClaimID, existing.Token
			request.PreviousRevision, request.PreviousExpiresAt = existing.Revision, existing.ExpiresAt
		} else if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			return s.handle(cmd, readErr)
		}
		request.ClaimID, request.Token = randomHex(16), randomHex(32)
		if request.SessionID == "" {
			request.SessionID = randomHex(16)
		}
	}
	maxHold, err := resolveRemoteMaxHold(ctx, backend.HTTP, maxHoldFlag, maxHoldSet)
	if err != nil {
		if classified := reason.As(err); classified != nil {
			if _, ok := classified.Details["commitState"]; !ok {
				classified.With("commitState", "not-committed")
			}
		}
		return s.handle(cmd, err)
	}
	request.MaxHold = maxHold
	waitUntil := time.Now().Add(wait)
	for {
		grant, err := backend.API.Acquire(ctx, request)
		if err == nil {
			return writeLeaseResult(s, cmd, "acquire", acquireFields(grant))
		}
		classified := reason.As(err)
		if wait == 0 || classified == nil || classified.Reason != reason.ReasonAlreadyClaimed {
			return s.handle(cmd, mutationFailure(err, request.ClaimID, request.ClaimID, request.HandlePath))
		}
		remaining := min(time.Until(waitUntil), 30*time.Second)
		if remaining <= 0 {
			expired := reason.New(reason.ReasonWaitTimeout, "bounded acquire wait expired").With("holder", classified.Details["holder"])
			return s.handle(cmd, mutationFailure(expired, request.ClaimID, request.ClaimID, request.HandlePath))
		}
		if _, watchErr := backend.API.Watch(ctx, watchpkg.Request{Resources: resources, Until: "free", Timeout: remaining}); watchErr != nil {
			return s.handle(cmd, watchErr)
		}
	}

}

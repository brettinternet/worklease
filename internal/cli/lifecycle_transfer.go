package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/brettinternet/worklease/internal/handle"
	"github.com/brettinternet/worklease/internal/lease"
	"github.com/brettinternet/worklease/internal/reason"
	urfave "github.com/urfave/cli/v3"
)

func transferActionReal(s *boundary) func(context.Context, *urfave.Command) error {
	return func(ctx context.Context, cmd *urfave.Command) error {
		if strings.TrimSpace(cmd.String("successor-handle")) == "" {
			return s.handle(cmd, reason.Invalid("transfer requires --successor-handle"))
		}
		if err := ValidateSelection(cmd, true); err != nil {
			return s.handle(cmd, err)
		}
		deadline, err := requestDeadlineCLI(cmd)
		if err != nil {
			return s.handle(cmd, err)
		}
		backend, err := authorityFor(ctx, cmd, true)
		if err != nil {
			return s.handle(cmd, err)
		}
		defer backend.Close()
		successorPath := filepath.Clean(strings.TrimSpace(cmd.String("successor-handle")))
		var grant lease.Grant
		if backend.Remote {
			grant, err = remoteTransfer(ctx, cmd, backend, successorPath, deadline)
		} else {
			grant, err = localTransfer(ctx, cmd, backend, successorPath, deadline)
		}
		if err != nil {
			return s.handle(cmd, err)
		}
		return writeLeaseResult(s, cmd, "transfer", transferFields(grant, successorPath))
	}
}

func remoteTransfer(ctx context.Context, cmd *urfave.Command, backend *authorityContext, successorPath string, deadline time.Time) (lease.Grant, error) {
	if hasExplicitCredentialFlags(cmd, true) {
		return lease.Grant{}, reason.Invalid("remote transfer requires a named predecessor handle")
	}
	predecessorPath, err := acquireHandlePath(ctx, cmd, backend.Config, backend.AuthorityID(), true)
	if err != nil {
		return lease.Grant{}, err
	}
	if predecessorPath == successorPath {
		return lease.Grant{}, reason.Invalid("successor handle must differ from predecessor")
	}
	h, err := handle.Read(predecessorPath)
	if err != nil {
		return lease.Grant{}, err
	}
	if h.AuthorityID != backend.AuthorityID() {
		return lease.Grant{}, reason.New(reason.ReasonAuthorityMismatch, "handle authority does not match")
	}
	if pendingErr := pendingAcquireRecovery(&h, predecessorPath); pendingErr != nil {
		return lease.Grant{}, pendingErr
	}
	toAgent, toSession := strings.TrimSpace(cmd.String("to-agent")), strings.TrimSpace(cmd.String("to-session"))
	if toAgent == "" || toSession == "" {
		return lease.Grant{}, reason.Invalid("successor identity is required")
	}
	ttl := cmd.Duration("ttl")
	if ttl == 0 {
		ttl = backend.Config.TTL
	}
	request := lease.TransferRequest{
		OperationID:         strings.TrimSpace(cmd.String("operation-id")),
		SuccessorHandlePath: successorPath,
		ToAgent:             toAgent,
		ToSession:           toSession,
		ToWorkKey:           defaultWorkKey(cmd.String("to-work-key"), h.Resources),
		TTL:                 ttl,
		RequestNotAfter:     deadline,
	}
	if h.PendingRequest != nil {
		if h.PendingRequest.Kind != "transfer" {
			return lease.Grant{}, reason.New(reason.ReasonHandleInUse, "pending request requires recovery")
		}
		var saved struct {
			OperationID, SuccessorClaimID, ToAgent, ToSession, ToWorkKey string
			TTLMicros                                                    int64
		}
		if json.Unmarshal(h.PendingRequest.Request, &saved) != nil {
			return lease.Grant{}, reason.New(reason.ReasonOperationRequestMismatch, "pending transfer request is invalid")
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
		return lease.Grant{}, mutationFailure(err, h.ClaimID, request.OperationID, predecessorPath)
	}
	return grant, nil
}

func localTransfer(ctx context.Context, cmd *urfave.Command, backend *authorityContext, successorPath string, deadline time.Time) (lease.Grant, error) {
	svc, st, cfg := backend.Local, backend.Store, backend.Config
	explicit := hasExplicitCredentialFlags(cmd, true)
	predecessorPath := ""
	if !explicit {
		var err error
		predecessorPath, err = acquireHandlePath(ctx, cmd, cfg, backend.AuthorityID(), true)
		if err != nil {
			return lease.Grant{}, err
		}
		if filepath.Clean(predecessorPath) == successorPath {
			return lease.Grant{}, reason.Invalid("successor handle must differ from predecessor")
		}
	}
	lockPaths := []string{successorPath + ".lock"}
	if predecessorPath != "" {
		lockPaths = append(lockPaths, predecessorPath+".lock")
	}
	locks, err := handle.AcquireLocks(ctx, lockPaths...)
	if err != nil {
		return lease.Grant{}, err
	}
	defer func() {
		for _, l := range locks {
			_ = l.Close()
		}
	}()
	predecessorLock := lockForPath(locks, predecessorPath)
	successorLock := lockForPath(locks, successorPath)
	var h *handle.Handle
	hp := predecessorPath
	var c lease.Credentials
	if explicit {
		token, e := tokenFromCommand(cmd, "token-file", "token-fd")
		if e != nil {
			return lease.Grant{}, e
		}
		c = lease.Credentials{AuthorityID: st.AuthorityID(), ClaimID: cmd.String("claim-id"), Token: token, Revision: cmd.Int64("revision")}
		if successor, readErr := successorLock.Read(successorPath); readErr == nil && successor.State == "pending" && successor.PendingRequest != nil && successor.PendingRequest.Kind == "transfer" && inputString(successor.PendingRequest.Inputs, "claimId") == c.ClaimID {
			if successor.AuthorityID != st.AuthorityID() {
				return lease.Grant{}, reason.New(reason.ReasonAuthorityMismatch, "successor handle authority does not match")
			}
			if successor.RecoveryRequest != nil {
				return lease.Grant{}, reason.New(reason.ReasonHandleInUse, "pending recovery requires reconciliation")
			}
			h = &handle.Handle{SchemaVersion: 1, AuthorityID: c.AuthorityID, ClaimID: c.ClaimID, Token: c.Token, Revision: c.Revision, Resources: append([]string(nil), successor.Resources...), ExpiresAt: time.Now().Add(time.Second), AgentID: "stateless", SessionID: "stateless", LocalReplaceAllowed: successor.LocalReplaceAllowed, State: "ready"}
		} else {
			status, statusErr := svc.Status(ctx, lease.Selector{ClaimID: c.ClaimID})
			if statusErr != nil || status.Claim == nil {
				return lease.Grant{}, reason.New(reason.ReasonStaleClaim, "claim is not current")
			}
			h = &handle.Handle{SchemaVersion: 1, AuthorityID: c.AuthorityID, ClaimID: c.ClaimID, Token: c.Token, Revision: c.Revision, Resources: append([]string(nil), status.Claim.Resources...), ExpiresAt: status.Claim.ExpiresAt, AgentID: status.Claim.AgentID, SessionID: status.Claim.SessionID, LocalReplaceAllowed: status.Claim.LocalReplaceAllowed, State: "ready"}
		}
		hp = ""
	} else {
		loaded, e := predecessorLock.Read(predecessorPath)
		if e != nil {
			return lease.Grant{}, e
		}
		if loaded.AuthorityID != st.AuthorityID() {
			return lease.Grant{}, reason.New(reason.ReasonAuthorityMismatch, "handle authority does not match")
		}
		h = &loaded
		c = lease.Credentials{AuthorityID: loaded.AuthorityID, ClaimID: loaded.ClaimID, Token: loaded.Token, Revision: loaded.Revision}
	}
	if h != nil && h.RecoveryRequest != nil {
		return lease.Grant{}, reason.New(reason.ReasonHandleInUse, "pending recovery requires reconciliation")
	}
	if h != nil && h.PendingRequest != nil && h.PendingRequest.Kind != "transfer" {
		return lease.Grant{}, reason.New(reason.ReasonHandleInUse, "pending request requires recovery")
	}
	if h != nil && h.PendingRequest != nil && h.PendingRequest.Kind == "transfer" {
		return replayLocalPredecessorTransfer(ctx, cmd, svc, st.AuthorityID(), c, h, hp, successorPath, deadline, predecessorLock, successorLock)
	}
	if explicit {
		if g, replayed, replayErr := replayLocalStatelessTransfer(ctx, cmd, svc, st.AuthorityID(), c, successorPath, deadline, successorLock); replayed {
			return g, replayErr
		}
	}
	successorID, successor := randomHex(16), randomHex(32)
	if explicit && strings.TrimSpace(cmd.String("operation-id")) == "" {
		return lease.Grant{}, reason.Invalid("stateless mutations require --operation-id")
	}
	op, err := operationID(cmd, nil)
	if err != nil {
		return lease.Grant{}, err
	}
	if strings.TrimSpace(cmd.String("to-agent")) == "" || strings.TrimSpace(cmd.String("to-session")) == "" {
		return lease.Grant{}, reason.Invalid("successor identity is required")
	}
	ttl, err := parseTTLFlag(cmd, svc.DefaultTTL())
	if err != nil {
		return lease.Grant{}, err
	}
	toWorkKey := defaultWorkKey(cmd.String("to-work-key"), h.Resources)
	inputs := map[string]any{"kind": "transfer", "authorityId": c.AuthorityID, "claimId": c.ClaimID, "successorClaimId": successorID, "successorHandle": successorPath, "toAgent": cmd.String("to-agent"), "toSession": cmd.String("to-session"), "toWorkKey": toWorkKey, "ttl": ttl.Microseconds(), "requestNotAfter": deadline.UTC().UnixMicro()}
	transferHash := requestHashCLI(inputs)
	sh := handle.Handle{SchemaVersion: 1, AuthorityID: c.AuthorityID, ClaimID: successorID, Token: successor, Resources: h.Resources, AgentID: cmd.String("to-agent"), SessionID: cmd.String("to-session"), State: "pending", LocalReplaceAllowed: h.LocalReplaceAllowed, PendingRequest: &handle.PendingRequest{OperationID: op, Kind: "transfer", AuthorityID: c.AuthorityID, ClaimID: successorID, RequestHash: transferHash, RequestNotAfter: deadline, Inputs: inputs, SuccessorToken: successor}}
	if _, e := os.Lstat(successorPath); e == nil {
		if _, readErr := successorLock.Read(successorPath); readErr != nil {
			return lease.Grant{}, readErr
		}
		return lease.Grant{}, reason.New(reason.ReasonHandleInUse, "successor handle is already in use")
	} else if !os.IsNotExist(e) {
		return lease.Grant{}, reason.New(reason.ReasonHandleUnsafe, "successor handle path is unsafe")
	}
	predecessorReady := *h
	if hp != "" {
		h.State = "pending"
		h.PendingRequest = &handle.PendingRequest{OperationID: op, Kind: "transfer", AuthorityID: h.AuthorityID, ClaimID: h.ClaimID, RequestHash: transferHash, RequestNotAfter: deadline, Inputs: inputs, SuccessorToken: successor}
		if err := predecessorLock.Write(hp, *h); err != nil {
			return lease.Grant{}, err
		}
	}
	if err := successorLock.Write(successorPath, sh); err != nil {
		if hp != "" {
			_ = predecessorLock.Write(hp, predecessorReady)
		}
		return lease.Grant{}, err
	}
	g, err := svc.Transfer(ctx, c, lease.TransferRequest{OperationID: op, SuccessorClaimID: successorID, SuccessorToken: successor, ToAgent: cmd.String("to-agent"), ToSession: cmd.String("to-session"), ToWorkKey: toWorkKey, TTL: ttl, RequestNotAfter: deadline})
	if err != nil {
		if isDefinitiveNoCommit(err) {
			if hp != "" {
				clearPending(hp, h, predecessorLock)
			}
			_ = successorLock.Remove(successorPath)
		}
		pendingPath := hp
		if pendingPath == "" {
			pendingPath = successorPath
		}
		return lease.Grant{}, mutationFailure(err, c.ClaimID, op, pendingPath)
	}
	sh.State, sh.ExpiresAt, sh.PendingRequest = "ready", g.ExpiresAt, nil
	if g.Revision > sh.Revision {
		sh.Revision = g.Revision
	}
	if err := successorLock.Write(successorPath, sh); err != nil {
		return lease.Grant{}, committedHandleFailure(err, g.Receipt, successorPath, c.ClaimID, op)
	}
	if hp != "" {
		if err := predecessorLock.Remove(hp); err != nil {
			return lease.Grant{}, committedHandleFailure(err, g.Receipt, hp, c.ClaimID, op)
		}
	}
	return g, nil
}

func replayLocalPredecessorTransfer(ctx context.Context, cmd *urfave.Command, svc *lease.Service, authorityID string, c lease.Credentials, h *handle.Handle, hp, successorPath string, deadline time.Time, predecessorLock, successorLock *handle.Lock) (lease.Grant, error) {
	p := h.PendingRequest
	if _, e := operationID(cmd, p); e != nil {
		return lease.Grant{}, e
	}
	successorID := inputString(p.Inputs, "successorClaimId")
	sh, readErr := successorLock.Read(successorPath)
	if readErr != nil {
		if classified := reason.As(readErr); classified == nil || classified.Reason != reason.ReasonHandleMalformed {
			return lease.Grant{}, readErr
		}
		sh = handle.Handle{SchemaVersion: 1, AuthorityID: h.AuthorityID, ClaimID: successorID, Token: p.SuccessorToken, Resources: append([]string(nil), h.Resources...), AgentID: inputString(p.Inputs, "toAgent"), SessionID: inputString(p.Inputs, "toSession"), State: "pending", LocalReplaceAllowed: h.LocalReplaceAllowed, PendingRequest: &handle.PendingRequest{OperationID: p.OperationID, Kind: "transfer", AuthorityID: h.AuthorityID, ClaimID: successorID, RequestHash: p.RequestHash, RequestNotAfter: p.RequestNotAfter, Inputs: p.Inputs, SuccessorToken: p.SuccessorToken}}
		if e := successorLock.Write(successorPath, sh); e != nil {
			return lease.Grant{}, e
		}
	}
	if sh.RecoveryRequest != nil {
		return lease.Grant{}, reason.New(reason.ReasonHandleInUse, "pending recovery requires reconciliation")
	}
	if (sh.State != "pending" && sh.State != "ready") || sh.ClaimID != successorID || sh.PendingRequest != nil && sh.PendingRequest.OperationID != p.OperationID || sh.AuthorityID != authorityID || sh.Token != p.SuccessorToken {
		return lease.Grant{}, reason.New(reason.ReasonOperationRequestMismatch, "pending transfer recovery requires its successor handle")
	}
	if filepath.Clean(inputString(p.Inputs, "successorHandle")) != successorPath ||
		(cmd.String("to-agent") != "" && cmd.String("to-agent") != sh.AgentID) ||
		(cmd.String("to-session") != "" && cmd.String("to-session") != sh.SessionID) ||
		(cmd.IsSet("to-work-key") && cmd.String("to-work-key") != inputString(p.Inputs, "toWorkKey")) ||
		(cmd.IsSet("ttl") && cmd.Duration("ttl").Microseconds() != int64(inputDuration(p.Inputs, "ttl", 0)/time.Microsecond)) ||
		(cmd.IsSet("request-not-after") && !deadline.Equal(p.RequestNotAfter)) {
		return lease.Grant{}, reason.New(reason.ReasonOperationRequestMismatch, "pending transfer request differs")
	}
	g, replayErr := svc.Transfer(ctx, c, lease.TransferRequest{OperationID: p.OperationID, SuccessorClaimID: sh.ClaimID, SuccessorToken: sh.Token, ToAgent: sh.AgentID, ToSession: sh.SessionID, ToWorkKey: inputString(p.Inputs, "toWorkKey"), TTL: inputDuration(p.Inputs, "ttl", svc.DefaultTTL()), RequestNotAfter: p.RequestNotAfter})
	if replayErr != nil {
		if isDefinitiveNoCommit(replayErr) {
			clearPending(hp, h, predecessorLock)
			_ = successorLock.Remove(successorPath)
		}
		return lease.Grant{}, mutationFailure(replayErr, c.ClaimID, p.OperationID, hp)
	}
	sh.State, sh.ExpiresAt, sh.PendingRequest = "ready", g.ExpiresAt, nil
	if g.Revision > sh.Revision {
		sh.Revision = g.Revision
	}
	if e := successorLock.Write(successorPath, sh); e != nil {
		return lease.Grant{}, committedHandleFailure(e, g.Receipt, successorPath, c.ClaimID, p.OperationID)
	}
	if e := predecessorLock.Remove(hp); e != nil {
		return lease.Grant{}, committedHandleFailure(e, g.Receipt, hp, c.ClaimID, p.OperationID)
	}
	return g, nil
}

func replayLocalStatelessTransfer(ctx context.Context, cmd *urfave.Command, svc *lease.Service, authorityID string, c lease.Credentials, successorPath string, deadline time.Time, successorLock *handle.Lock) (lease.Grant, bool, error) {
	if _, statErr := os.Lstat(successorPath); statErr == nil {
		sh, readErr := successorLock.Read(successorPath)
		if readErr != nil {
			return lease.Grant{}, true, readErr
		}
		p := sh.PendingRequest
		if sh.AuthorityID != authorityID {
			return lease.Grant{}, true, reason.New(reason.ReasonAuthorityMismatch, "successor handle authority does not match")
		}
		if sh.RecoveryRequest != nil {
			return lease.Grant{}, true, reason.New(reason.ReasonHandleInUse, "pending recovery requires reconciliation")
		}
		if sh.State != "pending" || p == nil || p.Kind != "transfer" || inputString(p.Inputs, "claimId") != c.ClaimID || filepath.Clean(inputString(p.Inputs, "successorHandle")) != successorPath {
			return lease.Grant{}, true, reason.New(reason.ReasonHandleInUse, "successor handle is already in use")
		}
		if _, e := operationID(cmd, p); e != nil {
			return lease.Grant{}, true, e
		}
		if (cmd.String("to-agent") != "" && cmd.String("to-agent") != sh.AgentID) || (cmd.String("to-session") != "" && cmd.String("to-session") != sh.SessionID) || (cmd.IsSet("to-work-key") && cmd.String("to-work-key") != inputString(p.Inputs, "toWorkKey")) || (cmd.IsSet("ttl") && cmd.Duration("ttl") != inputDuration(p.Inputs, "ttl", 0)) || (cmd.IsSet("request-not-after") && !deadline.Equal(p.RequestNotAfter)) {
			return lease.Grant{}, true, reason.New(reason.ReasonOperationRequestMismatch, "pending transfer request differs")
		}
		g, replayErr := svc.Transfer(ctx, c, lease.TransferRequest{OperationID: p.OperationID, SuccessorClaimID: sh.ClaimID, SuccessorToken: sh.Token, ToAgent: sh.AgentID, ToSession: sh.SessionID, ToWorkKey: inputString(p.Inputs, "toWorkKey"), TTL: inputDuration(p.Inputs, "ttl", svc.DefaultTTL()), RequestNotAfter: p.RequestNotAfter})
		if replayErr != nil {
			if isDefinitiveNoCommit(replayErr) {
				_ = successorLock.Remove(successorPath)
			}
			return lease.Grant{}, true, mutationFailure(replayErr, c.ClaimID, p.OperationID, successorPath)
		}
		sh.State, sh.ExpiresAt, sh.PendingRequest = "ready", g.ExpiresAt, nil
		if g.Revision > sh.Revision {
			sh.Revision = g.Revision
		}
		if e := successorLock.Write(successorPath, sh); e != nil {
			return lease.Grant{}, true, committedHandleFailure(e, g.Receipt, successorPath, c.ClaimID, p.OperationID)
		}
		return g, true, nil
	} else if !os.IsNotExist(statErr) {
		return lease.Grant{}, true, reason.New(reason.ReasonHandleUnsafe, "successor handle path is unsafe")
	}
	return lease.Grant{}, false, nil
}

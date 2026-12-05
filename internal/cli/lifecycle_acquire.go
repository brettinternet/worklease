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

type acquireOptions struct {
	Resources           []string
	SessionID           string
	WorkKey             string
	HandlePath          string
	TTL                 time.Duration
	Wait                time.Duration
	PollInterval        time.Duration
	MaxHold             time.Duration
	MaxHoldSet          bool
	CoordinationOnly    bool
	LocalReplaceAllowed bool
	RequestNotAfter     time.Time
	RequestNotAfterSet  bool
}

func validateRemoteMaxHold(maxHold time.Duration, set bool) error {
	if !set {
		return nil
	}
	if maxHold < time.Second || maxHold > 24*time.Hour {
		return reason.Invalid("max-hold must be between 1s and 24h")
	}
	return nil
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

// replayPendingRemoteAcquireClaim recovers the exact retained acquire request.
// When the caller also supplied acquisition inputs, they must match the
// retained selection and maxHold: recovery replays the original request and
// never substitutes a different one.
func replayPendingRemoteAcquireClaim(ctx context.Context, backend *authorityContext, path string, resources []string, sessionID string, maxHold time.Duration, maxHoldSet bool) (lease.Grant, bool, error) {
	existing, err := handle.Read(path)
	if err != nil || existing.PendingRequest == nil {
		return lease.Grant{}, false, nil
	}
	if existing.AuthorityID != backend.AuthorityID() {
		return lease.Grant{}, true, reason.New(reason.ReasonAuthorityMismatch, "handle authority does not match")
	}
	if existing.RecoveryRequest != nil {
		return lease.Grant{}, true, reason.New(reason.ReasonHandleInUse, "pending recovery requires reconciliation")
	}
	if existing.PendingRequest.Kind != "acquire" {
		return lease.Grant{}, true, reason.New(reason.ReasonHandleInUse, "pending request requires recovery")
	}
	if maxHoldErr := validateRemoteMaxHold(maxHold, maxHoldSet); maxHoldErr != nil {
		return lease.Grant{}, true, maxHoldErr
	}
	if len(resources) > 0 || maxHoldSet {
		// A fresh acquire for another session must not adopt this handle's request.
		if len(resources) > 0 && sessionID != "" && sessionID != existing.SessionID {
			return lease.Grant{}, true, pendingAcquireRecovery(&existing, path)
		}
		var retained struct {
			Resources     []string `json:"resources"`
			MaxHoldMicros int64    `json:"maxHoldMicros"`
		}
		if json.Unmarshal(existing.PendingRequest.Request, &retained) != nil {
			return lease.Grant{}, true, reason.New(reason.ReasonOperationRequestMismatch, "pending acquire request is invalid")
		}
		if len(resources) > 0 && !sameResourceSelection(retained.Resources, resources) {
			return lease.Grant{}, true, pendingAcquireRecovery(&existing, path)
		}
		if maxHoldSet && maxHold.Microseconds() != retained.MaxHoldMicros {
			return lease.Grant{}, true, pendingAcquireRecovery(&existing, path)
		}
	}
	response, replayErr := backend.HTTP.ReplayHandle(ctx, path)
	if replayErr != nil {
		return lease.Grant{}, true, mutationFailure(replayErr, existing.ClaimID, existing.PendingRequest.OperationID, path)
	}
	var grant lease.Grant
	if err := json.Unmarshal(response.Result, &grant); err != nil {
		return lease.Grant{}, true, reason.New(reason.ReasonUnknownOutcome, "remote mutation result could not be validated").With("commitState", "unknown")
	}
	return grant, true, nil
}

func acquireActionReal(s *boundary) func(context.Context, *urfave.Command) error {
	return func(ctx context.Context, cmd *urfave.Command) error {
		if err := refuseAcquireInsideRun(cmd); err != nil {
			return s.handle(cmd, err)
		}
		explicitHandle := explicitHandlePath(cmd) != ""
		if cmd.Bool("no-handle") && explicitHandle {
			return s.handle(cmd, reason.New(reason.ReasonCredentialSourceConflict, "--no-handle cannot be mixed with a handle"))
		}
		// A bare explicit handle carries no resource input only when it selects
		// a remote pending request for exact recovery. Every other form, and the
		// local authority, still validates its acquisition inputs before any
		// store is opened.
		selection, err := profileSelection(cmd)
		if err != nil {
			return s.handle(cmd, err)
		}
		bareHandleRecovery := explicitHandle && selection.Profile != nil && !resourceInputSupplied(cmd)
		var in ResourceInput
		if !bareHandleRecovery {
			in, err = ResolveResourceInput(cmd)
			if err != nil {
				return s.handle(cmd, err)
			}
		}
		backend, err := authorityForSelection(ctx, cmd, true, selection)
		if err != nil {
			return s.handle(cmd, err)
		}
		defer backend.Close()
		resources := make([]string, 0, len(in.Keys))
		for _, key := range in.Keys {
			resources = append(resources, key.Resource)
		}
		maxHold, maxHoldSet := cmd.Duration("max-hold"), cmd.IsSet("max-hold")
		if backend.Remote && explicitHandle {
			path, pathErr := acquireHandlePath(ctx, cmd, backend.Config, backend.AuthorityID(), true)
			if pathErr != nil {
				return s.handle(cmd, pathErr)
			}
			if grant, replayed, replayErr := replayPendingRemoteAcquireClaim(ctx, backend, path, resources, backend.Config.SessionID, maxHold, maxHoldSet); replayed {
				if replayErr != nil {
					return s.handle(cmd, replayErr)
				}
				return writeLeaseResult(s, cmd, "acquire", acquireFields(grant))
			}
		}
		if bareHandleRecovery {
			return s.handle(cmd, reason.New(reason.ReasonInvalidResource, "one resource input is required"))
		}
		if backend.Remote && cmd.IsSet("poll-interval") {
			return s.handle(cmd, reason.Invalid("poll-interval is local-only"))
		}
		if !backend.Remote && maxHoldSet {
			return s.handle(cmd, reason.Invalid("max-hold is remote-only"))
		}
		if cmd.Bool("no-handle") {
			grant, err := acquireStateless(ctx, cmd, backend, resources, in.Keys[0].LocalReplaceAllowed)
			if err != nil {
				return s.handle(cmd, err)
			}
			return writeLeaseResult(s, cmd, "acquire", acquireFields(grant))
		}
		if hasExplicitCredentialFlags(cmd, false) {
			return s.handle(cmd, reason.New(reason.ReasonCredentialSourceConflict, "explicit credentials require --no-handle"))
		}
		path, err := acquireHandlePath(ctx, cmd, backend.Config, backend.AuthorityID(), true)
		if err != nil {
			return s.handle(cmd, err)
		}
		deadline, err := requestDeadlineCLI(cmd)
		if err != nil {
			return s.handle(cmd, err)
		}
		opts := acquireOptions{
			Resources:           resources,
			SessionID:           backend.Config.SessionID,
			WorkKey:             cmd.String("work-key"),
			HandlePath:          path,
			TTL:                 cmd.Duration("ttl"),
			Wait:                cmd.Duration("wait"),
			PollInterval:        cmd.Duration("poll-interval"),
			MaxHold:             maxHold,
			MaxHoldSet:          maxHoldSet,
			CoordinationOnly:    cmd.Bool("coordination-only"),
			LocalReplaceAllowed: in.Keys[0].LocalReplaceAllowed,
			RequestNotAfter:     deadline,
			RequestNotAfterSet:  cmd.IsSet("request-not-after"),
		}
		grant, err := acquireHandleClaim(ctx, backend, opts)
		if err != nil {
			return s.handle(cmd, err)
		}
		return writeLeaseResult(s, cmd, "acquire", acquireFields(grant))
	}
}

func acquireStateless(ctx context.Context, cmd *urfave.Command, backend *authorityContext, resources []string, localReplaceAllowed bool) (lease.Grant, error) {
	cfg := backend.Config
	if backend.Remote {
		wait, err := parseWaitFlag(cmd)
		if err != nil {
			return lease.Grant{}, err
		}
		ttl, err := parseTTLFlag(cmd, cfg.TTL)
		if err != nil {
			return lease.Grant{}, err
		}
		maxHoldFlag, maxHoldSet := cmd.Duration("max-hold"), cmd.IsSet("max-hold")
		if err := validateRemoteMaxHold(maxHoldFlag, maxHoldSet); err != nil {
			return lease.Grant{}, err
		}
		deadline, err := requestDeadlineCLI(cmd)
		if err != nil {
			return lease.Grant{}, err
		}
		if strings.TrimSpace(cmd.String("claim-id")) == "" || strings.TrimSpace(cfg.SessionID) == "" {
			return lease.Grant{}, reason.Invalid("stateless acquire requires --claim-id and --session")
		}
		token, err := tokenFromCommand(cmd, "token-file", "token-fd")
		if err != nil {
			return lease.Grant{}, err
		}
		maxHold, err := resolveRemoteMaxHold(ctx, backend.HTTP, maxHoldFlag, maxHoldSet)
		if err != nil {
			if classified := reason.As(err); classified != nil {
				if _, ok := classified.Details["commitState"]; !ok {
					classified.With("commitState", "not-committed")
				}
			}
			return lease.Grant{}, err
		}
		request := lease.AcquireRequest{
			AuthorityID:         backend.AuthorityID(),
			Resources:           resources,
			ClaimID:             cmd.String("claim-id"),
			Token:               token,
			AgentID:             cfg.AgentID,
			SessionID:           cfg.SessionID,
			WorkKey:             defaultWorkKey(cmd.String("work-key"), resources),
			TTL:                 ttl,
			MaxHold:             maxHold,
			CoordinationOnly:    cmd.Bool("coordination-only"),
			LocalReplaceAllowed: localReplaceAllowed,
			RequestNotAfter:     deadline,
		}
		return acquireRemoteWithWait(ctx, backend, request, wait)
	}
	// --no-handle is the deliberately explicit stateless escape hatch.
	if strings.TrimSpace(cmd.String("claim-id")) == "" {
		return lease.Grant{}, reason.Invalid("stateless acquire requires --claim-id")
	}
	if strings.TrimSpace(cfg.SessionID) == "" {
		return lease.Grant{}, reason.Invalid("stateless acquire requires --session so retries preserve identity")
	}
	token, err := tokenFromCommand(cmd, "token-file", "token-fd")
	if err != nil {
		return lease.Grant{}, err
	}
	deadline, err := requestDeadlineCLI(cmd)
	if err != nil {
		return lease.Grant{}, err
	}
	return backend.Local.Acquire(ctx, lease.AcquireRequest{
		AuthorityID:         backend.Store.AuthorityID(),
		Resources:           resources,
		Token:               token,
		ClaimID:             cmd.String("claim-id"),
		AgentID:             cfg.AgentID,
		SessionID:           cfg.SessionID,
		WorkKey:             cmd.String("work-key"),
		TTL:                 cmd.Duration("ttl"),
		Wait:                cmd.Duration("wait"),
		PollInterval:        cmd.Duration("poll-interval"),
		CoordinationOnly:    cmd.Bool("coordination-only"),
		LocalReplaceAllowed: localReplaceAllowed,
		RequestNotAfter:     deadline,
	})
}

func acquireHandleClaim(ctx context.Context, backend *authorityContext, opts acquireOptions) (lease.Grant, error) {
	if opts.Wait < 0 || opts.Wait > time.Hour {
		return lease.Grant{}, reason.Invalid("wait must be between 0 and 1h")
	}
	if opts.TTL == 0 {
		opts.TTL = backend.Config.TTL
	}
	if opts.TTL < time.Second || opts.TTL > time.Hour {
		return lease.Grant{}, reason.Invalid("ttl must be between 1s and 1h")
	}
	if backend.Remote {
		return acquireRemoteHandle(ctx, backend, opts)
	}
	return acquireLocalHandle(ctx, backend, opts)
}

func acquireRemoteHandle(ctx context.Context, backend *authorityContext, opts acquireOptions) (lease.Grant, error) {
	if err := validateRemoteMaxHold(opts.MaxHold, opts.MaxHoldSet); err != nil {
		return lease.Grant{}, err
	}
	cfg := backend.Config
	request := lease.AcquireRequest{
		AuthorityID:         backend.AuthorityID(),
		Resources:           opts.Resources,
		AgentID:             cfg.AgentID,
		SessionID:           opts.SessionID,
		WorkKey:             defaultWorkKey(opts.WorkKey, opts.Resources),
		TTL:                 opts.TTL,
		HandlePath:          opts.HandlePath,
		CoordinationOnly:    opts.CoordinationOnly,
		LocalReplaceAllowed: opts.LocalReplaceAllowed,
		RequestNotAfter:     opts.RequestNotAfter,
	}
	existing, readErr := handle.Read(opts.HandlePath)
	if readErr == nil {
		if existing.AuthorityID != backend.AuthorityID() {
			return lease.Grant{}, reason.New(reason.ReasonAuthorityMismatch, "handle authority does not match")
		}
		if existing.RecoveryRequest != nil {
			return lease.Grant{}, reason.New(reason.ReasonHandleInUse, "pending recovery requires reconciliation")
		}
		if grant, replayed, replayErr := replayPendingRemoteAcquireClaim(ctx, backend, opts.HandlePath, opts.Resources, opts.SessionID, opts.MaxHold, opts.MaxHoldSet); replayed {
			return grant, replayErr
		}
		if existing.State != "ready" {
			return lease.Grant{}, reason.New(reason.ReasonHandleInUse, "handle is not ready")
		}
		current, statusErr := backend.API.Status(ctx, lease.Selector{ClaimID: existing.ClaimID})
		if statusErr != nil {
			return lease.Grant{}, statusErr
		}
		if len(current.Claims) != 0 || len(current.Resources) != 0 || current.Claim != nil && current.Claim.ClaimID != existing.ClaimID {
			return lease.Grant{}, reason.Invalid("remote status does not match claim")
		}
		if current.Claim != nil && current.Claim.Active {
			return lease.Grant{}, reason.New(reason.ReasonHandleInUse, "active handle is in use")
		}
		request.PreviousClaimID, request.PreviousToken = existing.ClaimID, existing.Token
		request.PreviousRevision, request.PreviousExpiresAt = existing.Revision, existing.ExpiresAt
	} else if _, statErr := os.Lstat(opts.HandlePath); !errors.Is(statErr, os.ErrNotExist) {
		return lease.Grant{}, readErr
	}
	request.ClaimID, request.Token = randomHex(16), randomHex(32)
	if request.SessionID == "" {
		request.SessionID = randomHex(16)
	}
	maxHold, err := resolveRemoteMaxHold(ctx, backend.HTTP, opts.MaxHold, opts.MaxHoldSet)
	if err != nil {
		if classified := reason.As(err); classified != nil {
			if _, ok := classified.Details["commitState"]; !ok {
				classified.With("commitState", "not-committed")
			}
		}
		return lease.Grant{}, err
	}
	request.MaxHold = maxHold
	return acquireRemoteWithWait(ctx, backend, request, opts.Wait)
}

func acquireRemoteWithWait(ctx context.Context, backend *authorityContext, request lease.AcquireRequest, wait time.Duration) (lease.Grant, error) {
	waitUntil := time.Now().Add(wait)
	for {
		grant, err := backend.API.Acquire(ctx, request)
		if err == nil {
			return grant, nil
		}
		classified := reason.As(err)
		if wait == 0 || classified == nil || classified.Reason != reason.ReasonAlreadyClaimed {
			return lease.Grant{}, mutationFailure(err, request.ClaimID, request.ClaimID, request.HandlePath)
		}
		remaining := min(time.Until(waitUntil), 30*time.Second)
		if remaining <= 0 {
			expired := reason.New(reason.ReasonWaitTimeout, "bounded acquire wait expired").With("holder", classified.Details["holder"])
			return lease.Grant{}, mutationFailure(expired, request.ClaimID, request.ClaimID, request.HandlePath)
		}
		if _, watchErr := backend.API.Watch(ctx, watchpkg.Request{Resources: request.Resources, Until: "free", Timeout: remaining}); watchErr != nil {
			return lease.Grant{}, watchErr
		}
	}
}

func acquireLocalHandle(ctx context.Context, backend *authorityContext, opts acquireOptions) (lease.Grant, error) {
	svc, st, cfg := backend.Local, backend.Store, backend.Config
	path := opts.HandlePath
	lock, err := handle.AcquireLock(ctx, path+".lock")
	if err != nil {
		return lease.Grant{}, err
	}
	defer lock.Close()
	var h handle.Handle
	if existing, re := lock.Read(path); re == nil {
		h = existing
		if h.AuthorityID != st.AuthorityID() {
			return lease.Grant{}, reason.New(reason.ReasonAuthorityMismatch, "handle authority does not match")
		}
	}
	claimID, token, session := h.ClaimID, h.Token, h.SessionID
	if h.State == "ready" && !h.ExpiresAt.After(time.Now()) {
		current, statusErr := svc.Status(ctx, lease.Selector{ClaimID: h.ClaimID})
		if statusErr != nil {
			return lease.Grant{}, statusErr
		}
		if current.Claim != nil && current.Claim.Active {
			h.Revision, h.ExpiresAt = current.Claim.Revision, current.Claim.ExpiresAt
			if writeErr := writeHandle(lock, path, h); writeErr != nil {
				return lease.Grant{}, writeErr
			}
			return lease.Grant{}, reason.New(reason.ReasonHandleInUse, "active handle is in use")
		}
		claimID, token, session = "", "", ""
	}
	if claimID == "" {
		claimID = randomHex(16)
		token = randomHex(32)
		session = opts.SessionID
		if session == "" {
			session = randomHex(16)
		}
	}
	if err := validateTokenCLI(token); err != nil {
		return lease.Grant{}, err
	}
	poll := opts.PollInterval
	if poll == 0 {
		poll = cfg.PollInterval
	}
	if poll < 10*time.Millisecond || poll > 30*time.Second {
		return lease.Grant{}, reason.Invalid("poll interval is invalid")
	}
	if err := validatePublicCLI("work key", opts.WorkKey, 1024, false); err != nil {
		return lease.Grant{}, err
	}
	deadline := opts.RequestNotAfter
	if deadline.IsZero() {
		deadline = defaultRequestDeadline(false)
	}
	if h.State == "pending" && h.PendingRequest != nil && !opts.RequestNotAfterSet {
		deadline = h.PendingRequest.RequestNotAfter
	}
	workKey := defaultWorkKey(opts.WorkKey, opts.Resources)
	inputs := acquireInputs(st.AuthorityID(), claimID, opts.Resources, cfg.AgentID, session, workKey, opts.TTL, opts.Wait, poll, opts.CoordinationOnly, opts.LocalReplaceAllowed, deadline)
	if h.State == "pending" {
		bindPendingHold(inputs, h.PendingRequest)
	}
	requestHash := acquireRequestHash(inputs)
	if h.State == "ready" && h.ExpiresAt.After(time.Now()) {
		return lease.Grant{}, reason.New(reason.ReasonHandleInUse, "active handle is in use")
	}
	if h.RecoveryRequest != nil {
		return lease.Grant{}, reason.New(reason.ReasonHandleInUse, "pending recovery requires reconciliation")
	}
	if h.State == "pending" {
		p := h.PendingRequest
		if p == nil || p.Kind != "acquire" || p.RequestHash != requestHash {
			return lease.Grant{}, reason.New(reason.ReasonOperationRequestMismatch, "pending acquire request differs")
		}
		holdUntil, legacyHash := pendingHoldUntilCLI(p, &h)
		g, replayErr := svc.Acquire(ctx, lease.AcquireRequest{AuthorityID: st.AuthorityID(), Resources: h.Resources, Token: h.Token, ClaimID: h.ClaimID, AgentID: h.AgentID, SessionID: h.SessionID, WorkKey: inputString(p.Inputs, "workKey"), TTL: inputDuration(p.Inputs, "ttl", opts.TTL), Wait: inputDuration(p.Inputs, "wait", 0), PollInterval: inputDuration(p.Inputs, "pollInterval", poll), CoordinationOnly: inputBool(p.Inputs, "coordinationOnly"), LocalReplaceAllowed: h.LocalReplaceAllowed, RequestNotAfter: p.RequestNotAfter, HoldUntil: holdUntil, LegacyRequestHash: legacyHash})
		if replayErr != nil {
			if isDefinitiveNoCommit(replayErr) {
				_ = lock.Remove(path)
			}
			return lease.Grant{}, mutationFailure(replayErr, h.ClaimID, p.OperationID, path)
		}
		ready := h
		ready.State, ready.Revision, ready.ExpiresAt = "ready", g.Revision, g.ExpiresAt
		ready.PendingRequest = nil
		if e := writeHandle(lock, path, ready); e != nil {
			return lease.Grant{}, committedHandleFailure(e, g.Receipt, path, h.ClaimID, p.OperationID)
		}
		return g, nil
	}
	pending := handle.Handle{SchemaVersion: 1, AuthorityID: st.AuthorityID(), ClaimID: claimID, Token: token, Resources: opts.Resources, AgentID: cfg.AgentID, SessionID: session, LocalReplaceAllowed: opts.LocalReplaceAllowed, State: "pending", PendingRequest: &handle.PendingRequest{OperationID: claimID, Kind: "acquire", AuthorityID: st.AuthorityID(), ClaimID: claimID, RequestHash: requestHash, RequestNotAfter: deadline, Inputs: inputs}}
	if err := writeHandle(lock, path, pending); err != nil {
		return lease.Grant{}, err
	}
	g, e := svc.Acquire(ctx, lease.AcquireRequest{AuthorityID: st.AuthorityID(), Resources: opts.Resources, Token: token, ClaimID: claimID, AgentID: cfg.AgentID, SessionID: session, WorkKey: workKey, TTL: opts.TTL, Wait: opts.Wait, PollInterval: poll, CoordinationOnly: opts.CoordinationOnly, LocalReplaceAllowed: opts.LocalReplaceAllowed, RequestNotAfter: deadline})
	if e != nil {
		if isDefinitiveNoCommit(e) {
			_ = lock.Remove(path)
		}
		return lease.Grant{}, mutationFailure(e, claimID, claimID, path)
	}
	ready := pending
	ready.State = "ready"
	ready.Revision = g.Revision
	ready.ExpiresAt = g.ExpiresAt
	ready.PendingRequest = nil
	if err := writeHandle(lock, path, ready); err != nil {
		return lease.Grant{}, committedHandleFailure(err, g.Receipt, path, claimID, claimID)
	}
	return g, nil
}

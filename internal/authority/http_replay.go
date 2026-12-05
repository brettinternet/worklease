package authority

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/brettinternet/worklease/internal/config"
	"github.com/brettinternet/worklease/internal/handle"
	"github.com/brettinternet/worklease/internal/lease"
	"github.com/brettinternet/worklease/internal/reason"
)

func requestDeadline(body []byte) (time.Time, error) {
	if !utf8.Valid(body) || duplicateJSON(body) != nil {
		return time.Time{}, reason.Invalid("mutation request is invalid")
	}
	var value map[string]json.RawMessage
	if err := json.Unmarshal(body, &value); err != nil {
		return time.Time{}, reason.Invalid("mutation request is invalid")
	}
	var deadline time.Time
	if err := json.Unmarshal(value["requestNotAfter"], &deadline); err != nil || deadline.IsZero() {
		return time.Time{}, reason.Invalid("mutation requestNotAfter is required")
	}
	return deadline, nil
}

func remotePath(path string) (mutating bool, known bool) {
	switch path {
	case "/.well-known/worklease", "/healthz", "/v1/installations/self", "/v1/claims/status", "/v1/claims/list", "/v1/claims/verify", "/v1/operations/inspect", "/v1/events", "/v1/history", "/v1/watch", "/v1/admin/installations/list", "/v1/admin/recovery/status":
		return false, true
	case "/v1/enroll", "/v1/claims/acquire", "/v1/claims/heartbeat", "/v1/claims/checkpoint", "/v1/claims/release", "/v1/claims/transfer", "/v1/operations/begin", "/v1/operations/renew", "/v1/operations/complete", "/v1/operations/reconcile", "/v1/admin/gc", "/v1/admin/invites/issue", "/v1/admin/installations/revoke", "/v1/admin/claims/revoke", "/v1/admin/recovery/reopen":
		return true, true
	default:
		return false, false
	}
}

func (c *HTTPClient) requestPreviouslyStaged(p PendingRequest, handlePath string) bool {
	if handlePath != "" {
		if h, err := handle.Read(handlePath); err == nil && h.PendingRequest != nil && h.PendingRequest.OperationID == p.OperationID && h.PendingRequest.RequestHash == p.RequestSHA256 && bytes.Equal(h.PendingRequest.Request, p.Request) {
			return true
		}
	}
	old, err := c.pending.Load(p.RequestID)
	return err == nil && old.RequestSHA256 == p.RequestSHA256 && bytes.Equal(old.Request, p.Request)
}

// operationStaged reports whether any earlier attempt durably staged id.
func (c *HTTPClient) operationStaged(id, handlePath string) bool {
	if handlePath != "" {
		if h, err := handle.Read(handlePath); err == nil && h.PendingRequest != nil && h.PendingRequest.OperationID == id {
			return true
		}
	}
	_, err := c.pending.Load(id)
	return err == nil
}

// stagingFailure classifies a durable pre-dispatch staging failure. A cause
// describing the request itself is preserved so the operator can distinguish a
// changed request from a persistence fault; every storage-layer cause, however
// the filesystem classified it, stays storage-failure.
func (c *HTTPClient) stagingFailure(err error, previouslyStaged bool, fallback string) error {
	var classified *reason.Error
	switch {
	case errors.Is(err, errPendingRequestMismatch), errors.Is(err, errHandlePending):
		classified = reason.New(reason.ReasonOperationRequestMismatch, "pending request differs")
	default:
		classified = reason.As(err)
		if classified == nil || !stagingRequestCause(classified.Reason) {
			classified = reason.New(reason.ReasonStorageFailure, fallback)
		}
	}
	state := "not-committed"
	if previouslyStaged {
		state = "unknown"
	}
	classified.With("commitState", state)
	return classified
}

// stagingRequestCause names the classified causes that describe the request or
// its ownership rather than the durable store's health.
func stagingRequestCause(name string) bool {
	switch name {
	case reason.ReasonOperationRequestMismatch, reason.ReasonHandleInUse, reason.ReasonRecoveryRequired,
		reason.ReasonAuthorityMismatch, reason.ReasonAuthorityRestored, reason.ReasonReplayExpired:
		return true
	}
	return false
}

func pendingRecoveryFailure(path string, pending *handle.PendingRequest) error {
	return reason.New(reason.ReasonRecoveryRequired, "pending acquire requires exact recovery before this lifecycle action").
		With("operationId", pending.OperationID).
		With("pendingPath", path).
		With("commitState", "not-committed").
		With("recoveryHint", fmt.Sprintf("rerun worklease acquire --handle <pendingPath> to replay operation %s exactly; substitute the separately reported pendingPath and do not change inputs", pending.OperationID))
}

func routeForHandleKind(kind string) (string, string, bool) {
	switch kind {
	case "acquire", "heartbeat", "checkpoint", "release", "transfer":
		return "/v1/claims/" + kind, kind, true
	case "exec":
		return "/v1/operations/begin", "operations/begin", true
	default:
		return "", "", false
	}
}

func (c *HTTPClient) profilePinMatches(pin string) bool {
	if pin == "" {
		return c.profile.CertificateSHA256 == "" && c.profile.NextCertificateSHA256 == ""
	}
	if c.profile.CertificateSHA256 == "" {
		return false
	}
	return pin == c.profile.CertificateSHA256 || (c.profile.NextCertificateSHA256 != "" && pin == c.profile.NextCertificateSHA256)
}

// ReplayHandle retries the exact request retained in a named remote handle.
func (c *HTTPClient) pendingTrustMatches(p PendingRequest) bool {
	return p.Endpoint != "" && p.Endpoint == c.profile.Endpoint && c.profilePinMatches(p.CertificateSHA256) && p.AuthorityID == c.profile.AuthorityID && p.ExpectedRestoreID == c.profile.RestoreID
}

func (c *HTTPClient) ReplayHandle(ctx context.Context, path string) (Response, error) {
	h, err := handle.Read(path)
	if err != nil {
		return Response{}, err
	}
	if h.PendingRequest == nil {
		return Response{}, reason.Invalid("handle has no pending request")
	}
	trust := PendingRequest{Endpoint: h.PendingRequest.Endpoint, CertificateSHA256: h.PendingRequest.CertificateSHA256, AuthorityID: h.PendingRequest.AuthorityID, ExpectedRestoreID: h.PendingRequest.ExpectedRestoreID}
	if !c.pendingTrustMatches(trust) {
		return Response{}, reason.New(reason.ReasonAuthorityMismatch, "pending request trust does not match profile")
	}
	route, kind, ok := routeForHandleKind(h.PendingRequest.Kind)
	if !ok {
		return Response{}, reason.Invalid("handle pending request kind is unsupported remotely")
	}
	if c.clock.ResampleNeeded() {
		if _, err := c.Metadata(ctx); err != nil {
			return Response{}, err
		}
	}
	spec := RequestSpec{Path: route, Body: h.PendingRequest.Request, Kind: kind, RequestID: h.PendingRequest.OperationID, Mutating: true, HandlePath: path, ClaimID: h.ClaimID, ClaimHandlePath: path}
	if kind == "acquire" {
		spec.NewClaimHandlePath = path
	} else {
		spec.ClaimHandlePath = path
		if kind == "transfer" {
			spec.NewClaimCredential = h.PendingRequest.SuccessorToken
			spec.NewClaimHandlePath, _ = h.PendingRequest.Inputs["newClaimHandleRef"].(string)
			if spec.NewClaimHandlePath == "" {
				return Response{}, reason.Invalid("pending transfer successor handle is missing")
			}
		}
	}
	response, err := c.Call(ctx, spec)
	if err != nil || kind == "operations/begin" {
		return response, err
	}
	pending := PendingRequest{RequestID: spec.RequestID, Kind: kind, Route: route, Request: spec.Body}
	if err := validateReplayResult(pending, response.Result); err != nil {
		return Response{}, reason.New(reason.ReasonUnknownOutcome, "remote mutation result could not be validated")
	}
	if kind == "acquire" || kind == "transfer" {
		var grant lease.Grant
		if err := decodeResult(response.Result, &grant); err != nil {
			return Response{}, reason.New(reason.ReasonUnknownOutcome, "remote mutation result could not be validated")
		}
		if kind == "acquire" {
			err = activateGrantHandle(path, grant)
		} else {
			err = activateTransferHandle(path, spec.NewClaimHandlePath, grant)
		}
		if err != nil {
			return Response{}, reason.New(reason.ReasonUnknownOutcome, "remote mutation result could not be validated")
		}
	} else if err := c.finalize(spec.RequestID, path); err != nil {
		return Response{}, err
	}
	return response, nil
}

func (c *HTTPClient) Replay(ctx context.Context, id string) (Response, error) {
	p, err := c.pending.Load(id)
	if err != nil {
		return Response{}, err
	}
	if !c.pendingTrustMatches(p) {
		return Response{}, reason.New(reason.ReasonAuthorityMismatch, "pending request trust does not match profile")
	}
	if p.Kind == "enroll" {
		return Response{}, reason.Invalid("enrollment replay requires the invite secret")
	}
	if c.clock.ResampleNeeded() {
		if _, err := c.Metadata(ctx); err != nil {
			return Response{}, err
		}
	}
	response, err := c.Call(ctx, RequestSpec{Path: p.Route, Body: p.Request, Kind: p.Kind, RequestID: p.RequestID, Mutating: true, CredentialPath: p.CredentialRef, ClaimHandlePath: p.ClaimHandleRef, ClaimCredentialPath: p.ClaimCredentialRef, NewClaimHandlePath: p.NewClaimHandleRef, NewClaimCredentialPath: p.NewClaimCredentialRef, TargetOperationID: p.TargetOperationID, TargetHandlePath: p.TargetHandleRef})
	if err != nil || p.Kind == "operations/begin" {
		return response, err
	}
	if err := validateReplayResult(p, response.Result); err != nil {
		return Response{}, reason.New(reason.ReasonUnknownOutcome, "remote mutation result could not be validated")
	}
	if err := c.finalize(p.RequestID, ""); err != nil {
		return Response{}, err
	}
	if (p.Kind == "operations/complete" || p.Kind == "operations/reconcile") && p.TargetOperationID != "" {
		handlePath := p.TargetHandleRef
		if p.Kind == "operations/complete" {
			handlePath = p.ClaimHandleRef
			if handlePath == "" {
				handlePath = p.TargetHandleRef
			}
		}
		if err := c.finalize(p.TargetOperationID, handlePath); err != nil {
			return Response{}, err
		}
	}
	return response, nil
}

func validateReplayResult(p PendingRequest, result json.RawMessage) error {
	var request map[string]json.RawMessage
	if err := json.Unmarshal(p.Request, &request); err != nil {
		return reason.Invalid("pending request is invalid")
	}
	field := func(name string) string {
		var value string
		_ = json.Unmarshal(request[name], &value)
		return value
	}
	claimID, operationID := field("claimId"), field("operationId")
	switch p.Kind {
	case "acquire":
		var out lease.Grant
		if err := decodeResult(result, &out); err != nil || validateResult(&out) != nil || out.ClaimID != claimID || out.Receipt.OperationID != claimID || out.Receipt.ClaimID != claimID {
			return reason.Invalid("replayed grant does not match request")
		}
	case "transfer":
		var out lease.Grant
		if err := decodeResult(result, &out); err != nil || validateResult(&out) != nil || out.ClaimID != field("successorClaimId") || out.Receipt.OperationID != operationID || out.Receipt.ClaimID != claimID {
			return reason.Invalid("replayed transfer does not match request")
		}
	case "heartbeat", "checkpoint", "release", "operations/renew", "operations/complete":
		var out lease.Receipt
		if err := decodeResult(result, &out); err != nil || validateResult(&out) != nil || out.ClaimID != claimID {
			return reason.Invalid("replayed receipt does not match request")
		}
		expected := operationID
		if p.Kind == "operations/renew" {
			expected = field("renewalId")
		}
		if out.OperationID != expected {
			return reason.Invalid("replayed receipt does not match request")
		}
	case "operations/reconcile":
		var out lease.ReconciliationReceipt
		if err := decodeResult(result, &out); err != nil || !out.Committed || out.OperationID != operationID || out.ResolverClaimID != claimID || out.TargetClaimID != field("targetClaimId") || out.TargetOperationID != field("targetOperationId") {
			return reason.Invalid("replayed reconciliation does not match request")
		}
	default:
		var out map[string]json.RawMessage
		if err := decodeStrict(result, &out); err != nil || out == nil {
			return reason.Invalid("remote replay result is invalid")
		}
	}
	return nil
}

// ReplayEnrollment retries the exact durable enrollment body. The invite is
// supplied afresh and is never stored in the pending record.
func (c *HTTPClient) ReplayEnrollment(ctx context.Context, id, invite string, profilePath config.ProfilePaths) (config.Profile, lease.EnrollResult, error) {
	p, err := c.pending.Load(id)
	if err != nil {
		return config.Profile{}, lease.EnrollResult{}, err
	}
	if p.Kind != "enroll" {
		return config.Profile{}, lease.EnrollResult{}, reason.Invalid("pending request is not enrollment")
	}
	if !hex64(invite) {
		return config.Profile{}, lease.EnrollResult{}, reason.New(reason.ReasonCredentialMalformed, "invite is malformed")
	}
	metadataVerified := false
	if p.Endpoint == "" {
		if p.CertificateSHA256 != "" || p.AuthorityID != c.profile.AuthorityID || c.profile.AuthorityID == "" {
			return config.Profile{}, lease.EnrollResult{}, reason.New(reason.ReasonAuthorityMismatch, "legacy pending enrollment trust cannot be established")
		}
		metadata, metadataErr := c.Metadata(ctx)
		if metadataErr != nil {
			return config.Profile{}, lease.EnrollResult{}, metadataErr
		}
		if metadata.AuthorityID != p.AuthorityID || metadata.RestoreID != p.ExpectedRestoreID {
			return config.Profile{}, lease.EnrollResult{}, reason.New(reason.ReasonAuthorityRestored, "pending enrollment authority incarnation changed")
		}
		if err := c.pending.BindTrust(p.RequestID, c.profile.Endpoint, c.profile.CertificateSHA256); err != nil {
			return config.Profile{}, lease.EnrollResult{}, reason.New(reason.ReasonStorageFailure, "legacy pending enrollment trust could not be durably upgraded")
		}
		p.Endpoint, p.CertificateSHA256 = c.profile.Endpoint, c.profile.CertificateSHA256
		c.profile.AuthorityID, c.profile.RestoreID = p.AuthorityID, p.ExpectedRestoreID
		metadataVerified = true
	}
	if p.Endpoint != c.profile.Endpoint || !c.profilePinMatches(p.CertificateSHA256) || p.AuthorityID != c.profile.AuthorityID {
		return config.Profile{}, lease.EnrollResult{}, reason.New(reason.ReasonAuthorityMismatch, "pending enrollment trust does not match profile")
	}
	if c.profile.RestoreID != "" && p.ExpectedRestoreID != c.profile.RestoreID {
		return config.Profile{}, lease.EnrollResult{}, reason.New(reason.ReasonAuthorityRestored, "pending enrollment authority incarnation changed")
	}
	if !metadataVerified {
		metadata, err := c.Metadata(ctx)
		if err != nil {
			return config.Profile{}, lease.EnrollResult{}, err
		}
		if metadata.AuthorityID != p.AuthorityID || metadata.RestoreID != p.ExpectedRestoreID {
			return config.Profile{}, lease.EnrollResult{}, reason.New(reason.ReasonAuthorityRestored, "pending enrollment authority incarnation changed")
		}
		c.profile.AuthorityID, c.profile.RestoreID = p.AuthorityID, p.ExpectedRestoreID
	}
	c.profile.Credential.Path = p.CredentialRef
	cred, err := handle.ReadCredential(p.CredentialRef)
	if err != nil {
		return config.Profile{}, lease.EnrollResult{}, err
	}
	response, err := c.Call(ctx, RequestSpec{Path: p.Route, Body: p.Request, Kind: p.Kind, RequestID: p.RequestID, Mutating: true, Invite: invite, NewCredential: cred, CredentialPath: p.CredentialRef})
	if err != nil {
		return config.Profile{}, lease.EnrollResult{}, err
	}
	return c.activateEnrollment(id, response, profilePath)
}

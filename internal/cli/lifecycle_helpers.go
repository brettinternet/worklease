package cli

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/brettinternet/worklease/internal/config"
	"github.com/brettinternet/worklease/internal/handle"
	"github.com/brettinternet/worklease/internal/lease"
	"github.com/brettinternet/worklease/internal/output"
	"github.com/brettinternet/worklease/internal/reason"
	urfave "github.com/urfave/cli/v3"
)

var writeHandleFile func(string, handle.Handle) error

func writeHandle(lock *handle.Lock, path string, h handle.Handle) error {
	if writeHandleFile != nil {
		return writeHandleFile(path, h)
	}
	if lock != nil {
		return lock.Write(path, h)
	}
	return handle.Write(path, h)
}

func explicitHandlePath(cmd *urfave.Command) string {
	if p := strings.TrimSpace(cmd.String("handle")); p != "" {
		return p
	}
	return strings.TrimSpace(os.Getenv("WORKLEASE_HANDLE"))
}

func hasExplicitCredentialFlags(cmd *urfave.Command, includeRevision bool) bool {
	if strings.TrimSpace(cmd.String("claim-id")) != "" || strings.TrimSpace(cmd.String("token-file")) != "" || cmd.IsSet("token-fd") {
		return true
	}
	return includeRevision && cmd.IsSet("revision")
}

func parseTTLFlag(cmd *urfave.Command, fallback time.Duration) (time.Duration, error) {
	ttl := cmd.Duration("ttl")
	if ttl == 0 {
		ttl = fallback
	}
	if ttl < time.Second || ttl > time.Hour {
		return 0, reason.Invalid("ttl must be between 1s and 1h")
	}
	return ttl, nil
}

func parseWaitFlag(cmd *urfave.Command) (time.Duration, error) {
	wait := cmd.Duration("wait")
	if wait < 0 || wait > time.Hour {
		return 0, reason.Invalid("wait must be between 0 and 1h")
	}
	return wait, nil
}

func defaultWorkKey(explicit string, resources []string) string {
	workKey := strings.TrimSpace(explicit)
	if workKey == "" {
		return strings.Join(resources, ",")
	}
	return workKey
}

func defaultRequestDeadline(remote bool) time.Time {
	if remote {
		return time.Time{}
	}
	return time.Now().UTC().Add(24 * time.Hour)
}

func tokenFromCommand(cmd *urfave.Command, fileFlag, fdFlag string) (string, error) {
	path := strings.TrimSpace(cmd.String(fileFlag))
	fdSet := fdFlag != "" && cmd.IsSet(fdFlag)
	if (path != "") == fdSet {
		return "", reason.New(reason.ReasonCredentialSourceConflict, "exactly one token source is required")
	}
	if path != "" {
		return handle.ReadCredential(path)
	}
	fd := cmd.Int(fdFlag)
	if fd < 0 {
		return "", reason.New(reason.ReasonCredentialUnsafe, "token descriptor is invalid")
	}
	return handle.ReadCredentialFD(fd)
}

func requestDeadlineCLI(cmd *urfave.Command) (time.Time, error) {
	selected, err := profileSelection(cmd)
	if err != nil {
		return time.Time{}, err
	}
	remote := selected.Profile != nil
	value := strings.TrimSpace(cmd.String("request-not-after"))
	if value == "" {
		if explicitHandlePath(cmd) != "" || !hasExplicitCredentialFlags(cmd, true) {
			return defaultRequestDeadline(remote), nil
		}
		return time.Time{}, reason.New(reason.ReasonReplayExpired, "request-not-after is required for stateless requests")
	}
	deadline, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, reason.Invalid("request-not-after must be RFC3339")
	}
	if remote {
		return deadline, nil
	}
	now := time.Now()
	if !deadline.After(now) || deadline.After(now.Add(24*time.Hour)) {
		return time.Time{}, reason.New(reason.ReasonReplayExpired, "request replay deadline must be within 24 hours")
	}
	return deadline, nil
}

func validateTokenCLI(v string) error {
	if len(v) != 64 {
		return reason.New(reason.ReasonCredentialMalformed, "credential must be 64 lowercase hexadecimal characters")
	}
	if _, err := hex.DecodeString(v); err != nil || v != strings.ToLower(v) {
		return reason.New(reason.ReasonCredentialMalformed, "credential must be 64 lowercase hexadecimal characters")
	}
	return nil
}

func writeLeaseResult(s *boundary, cmd *urfave.Command, operation string, fields map[string]any) error {
	if s.jsonRequested(cmd) {
		if operation == "status" || operation == "list" {
			return output.WritePublicSuccess(s.writer, operation, output.PublicResources(fields).(map[string]any))
		}
		jsonFields := fields
		if operation == "checkpoint" || operation == "transfer" {
			jsonFields = make(map[string]any, len(fields))
			for key, value := range fields {
				jsonFields[key] = value
			}
			delete(jsonFields, "checkpointBytes")
			if operation == "transfer" {
				delete(jsonFields, "resources")
				delete(jsonFields, "successorHandle")
			}
		}
		return output.WriteSuccess(s.writer, operation, output.PublicResources(jsonFields).(map[string]any))
	}
	switch operation {
	case "acquire":
		return writeAcquireText(s.writer, fields)
	case "status":
		return writeStatusText(s.writer, lease.Status{Claim: fields["claim"].(*lease.ClaimView), Resources: fields["resources"].([]lease.ResourceStatus)}, cmd.Bool("full"), output.ColorEnabled(s.writer))
	case "list":
		return writeListText(s.writer, fields["claims"].([]lease.ClaimView), cmd.Bool("full"), output.ColorEnabled(s.writer))
	case "heartbeat", "checkpoint", "release":
		return writeReceiptText(s.writer, fields["receipt"].(lease.Receipt), fields)
	case "transfer":
		return writeTransferText(s.writer, fields)
	case "verify":
		claim, _ := fields["claim"].(lease.ClaimView)
		unknown, _ := fields["unknownOperations"].([]string)
		return writeVerificationText(s.writer, &claim, unknown)
	default:
		return output.WriteText(s.writer, operation, fields)
	}
}

func acquireFields(g lease.Grant) map[string]any {
	return map[string]any{"claimId": g.ClaimID, "resources": g.Resources, "agentId": g.AgentID, "sessionId": g.SessionID, "workKey": g.WorkKey, "revision": g.Revision, "expiresAt": g.ExpiresAt, "authorityId": g.AuthorityID, "guarantee": g.Guarantee, "localReplaceAllowed": g.LocalReplaceAllowed, "receipt": g.Receipt, "recovery": g.Recovery, "unknownOperations": g.UnknownOperations}
}

func transferFields(g lease.Grant, successorHandle string) map[string]any {
	return map[string]any{"claimId": g.ClaimID, "resources": g.Resources, "agentId": g.AgentID, "sessionId": g.SessionID, "revision": g.Revision, "expiresAt": g.ExpiresAt, "authorityId": g.AuthorityID, "guarantee": g.Guarantee, "successorHandle": successorHandle}
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, e := rand.Read(b); e != nil {
		panic("secure random unavailable")
	}
	return hex.EncodeToString(b)
}

func acquireHandlePath(ctx context.Context, cmd *urfave.Command, cfg config.Config, authorityID string, migrate bool) (string, error) {
	if p := explicitHandlePath(cmd); p != "" {
		return filepath.Clean(p), nil
	}
	root, err := handle.ContextRoot(mustGetwd(), nil)
	if err != nil {
		return "", err
	}
	return contextualHandlePath(ctx, cfg, root, authorityID, migrate)
}

func contextualHandlePath(ctx context.Context, cfg config.Config, root, authorityID string, migrate bool) (string, error) {
	return handle.ResolveContextualPath(ctx, cfg.Home, root, cfg.SessionID, authorityID, migrate)
}

func mustGetwd() string {
	v, e := os.Getwd()
	if e != nil {
		return "."
	}
	return v
}

func openHandleForMutation(ctx context.Context, backend *authorityContext, path string) (lease.Credentials, *handle.Lock, *handle.Handle, error) {
	if backend.Remote {
		h, e := handle.Read(path)
		if e != nil {
			if isMissingHandle(e) {
				e = missingContextualClaim()
			}
			return lease.Credentials{}, nil, nil, e
		}
		if h.AuthorityID != backend.AuthorityID() {
			return lease.Credentials{}, nil, nil, reason.New(reason.ReasonAuthorityMismatch, "handle authority does not match")
		}
		return lease.Credentials{AuthorityID: backend.AuthorityID(), ClaimID: h.ClaimID, Token: h.Token, Revision: h.Revision, HandlePath: path, CredentialPath: backend.Profile.Credential.Path}, nil, &h, nil
	}
	lk, e := handle.AcquireLock(ctx, path+".lock")
	if e != nil {
		return lease.Credentials{}, nil, nil, e
	}
	h, e := lk.Read(path)
	if e != nil {
		lk.Close()
		if isMissingHandle(e) {
			e = missingContextualClaim()
		}
		return lease.Credentials{}, nil, nil, e
	}
	if h.AuthorityID != backend.AuthorityID() {
		lk.Close()
		return lease.Credentials{}, nil, nil, reason.New(reason.ReasonAuthorityMismatch, "handle authority does not match")
	}
	return lease.Credentials{AuthorityID: backend.AuthorityID(), ClaimID: h.ClaimID, Token: h.Token, Revision: h.Revision, HandlePath: path}, lk, &h, nil
}

func credsCLI(ctx context.Context, cmd *urfave.Command) (lease.Credentials, commandAuthority, io.Closer, *handle.Lock, *handle.Handle, string, error) {
	if err := ValidateSelection(cmd, true); err != nil {
		return lease.Credentials{}, nil, nil, nil, nil, "", err
	}
	backend, err := authorityFor(ctx, cmd, true)
	if err != nil {
		return lease.Credentials{}, nil, nil, nil, nil, "", err
	}
	cfg := backend.Config
	// Explicit credentials are the only stateless lifecycle mode. With no
	// explicit credential source, ordinary commands select the contextual file.
	if hasExplicitCredentialFlags(cmd, true) {
		token, e := tokenFromCommand(cmd, "token-file", "token-fd")
		if e != nil {
			backend.Close()
			return lease.Credentials{}, nil, nil, nil, nil, "", e
		}
		credentialPath := strings.TrimSpace(cmd.String("token-file"))
		if credentialPath != "" {
			credentialPath, e = filepath.Abs(credentialPath)
			if e != nil {
				backend.Close()
				return lease.Credentials{}, nil, nil, nil, nil, "", reason.New(reason.ReasonCredentialUnsafe, "credential path cannot be resolved")
			}
		}
		return lease.Credentials{AuthorityID: backend.AuthorityID(), ClaimID: cmd.String("claim-id"), Token: token, Revision: cmd.Int64("revision"), CredentialPath: credentialPath}, backend.API, backend, nil, nil, "", nil
	}
	if strings.TrimSpace(cmd.String("lease")) != "" {
		backend.Close()
		return lease.Credentials{}, nil, nil, nil, nil, "", reason.New(reason.ReasonInvalidArgument, "private lease references are only available through MCP")
	}
	path := strings.TrimSpace(cmd.String("handle"))
	if path == "" {
		var e error
		path, e = acquireHandlePath(ctx, cmd, cfg, backend.AuthorityID(), true)
		if e != nil {
			backend.Close()
			return lease.Credentials{}, nil, nil, nil, nil, "", e
		}
	}
	creds, lk, h, e := openHandleForMutation(ctx, backend, path)
	if e != nil {
		backend.Close()
		return lease.Credentials{}, nil, nil, nil, nil, "", e
	}
	return creds, backend.API, backend, lk, h, path, nil
}

func missingContextualClaim() *reason.Error {
	return reason.New(reason.ReasonClaimSelectionMissing, "no contextual claim is available; run worklease acquire --path FILE")
}

func isMissingHandle(err error) bool {
	classified := reason.As(err)
	return classified != nil && ((classified.Reason == reason.ReasonHandleMalformed && classified.Message == "handle is missing") ||
		(classified.Reason == reason.ReasonHandleUnsafe && classified.Message == "handle lock is unavailable"))
}

func beginHandleMutation(path string, h *handle.Handle, kind, op string, deadline time.Time, inputs map[string]any, locks ...*handle.Lock) error {
	if h == nil || h.SchemaVersion == handle.RemoteSchemaVersion {
		return nil
	}
	if h.PendingRequest != nil || h.RecoveryRequest != nil {
		return reason.New(reason.ReasonHandleInUse, "pending request requires recovery")
	}
	if !validHexID(op) {
		return reason.Invalid("operation ID must be 32 lowercase hex characters")
	}
	if deadline.IsZero() {
		return reason.New(reason.ReasonReplayExpired, "request-not-after is required")
	}
	// Explicit CLI mutations take the handle outside an MCP hold unless replaying
	// an already admitted pending request.
	if inputInt64(inputs, "holdUntil") == 0 {
		h.HoldUntil = time.Time{}
	}
	h.State = "pending"
	h.PendingRequest = &handle.PendingRequest{OperationID: op, Kind: kind, AuthorityID: h.AuthorityID, ClaimID: h.ClaimID, RequestHash: requestHashCLI(inputs), RequestNotAfter: deadline, Inputs: inputs}
	if len(locks) > 0 && locks[0] != nil {
		return locks[0].Write(path, *h)
	}
	return handle.Write(path, *h)
}

func operationID(cmd *urfave.Command, pending *handle.PendingRequest) (string, error) {
	return resolveOperationID(strings.TrimSpace(cmd.String("operation-id")), pending)
}

func resolveOperationID(value string, pending *handle.PendingRequest) (string, error) {
	if pending != nil {
		if value == "" {
			return pending.OperationID, nil
		}
		if value != pending.OperationID {
			return "", reason.New(reason.ReasonOperationRequestMismatch, "pending request differs")
		}
		return value, nil
	}
	if value == "" {
		return randomHex(16), nil
	}
	if !validHexID(value) {
		return "", reason.Invalid("operation ID must be 32 lowercase hex characters")
	}
	return value, nil
}

func validHexID(v string) bool {
	if len(v) != 32 {
		return false
	}
	b, err := hex.DecodeString(v)
	return err == nil && hex.EncodeToString(b) == v
}

func validatePublicCLI(name, value string, max int, required bool) error {
	if !required && value == "" {
		return nil
	}
	if value == "" || len([]byte(value)) > max || strings.TrimSpace(value) != value || strings.ContainsAny(value, "\x00\r\n") {
		return reason.Invalid(name + " is invalid")
	}
	return nil
}

func acquireInputs(authority, claim string, resources []string, agent, session, work string, ttl, wait, poll time.Duration, coordination, local bool, deadline time.Time) map[string]any {
	return map[string]any{"kind": "acquire", "authorityId": authority, "claimId": claim, "resources": resources, "agentId": agent, "sessionId": session, "workKey": work, "ttl": ttl.Microseconds(), "wait": wait.Microseconds(), "pollInterval": poll.Microseconds(), "requestNotAfter": deadline.UTC().UnixMicro(), "localReplaceAllowed": local, "coordinationOnly": coordination}
}

func acquireRequestHash(in map[string]any) string {
	intent := map[string]any{"kind": in["kind"], "authorityId": in["authorityId"], "claimId": in["claimId"], "resources": in["resources"], "agentId": in["agentId"], "sessionId": in["sessionId"], "workKey": in["workKey"], "ttl": in["ttl"], "requestNotAfter": in["requestNotAfter"], "localReplaceAllowed": in["localReplaceAllowed"], "coordinationOnly": in["coordinationOnly"]}
	if holdUntil := inputInt64(in, "holdUntil"); holdUntil != 0 {
		intent["holdUntil"] = holdUntil
	}
	return requestHashCLI(intent)
}

func inputString(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func inputBool(m map[string]any, key string) bool {
	if v, ok := m[key].(bool); ok {
		return v
	}
	return false
}

func inputInt64(m map[string]any, key string) int64 {
	if v, ok := m[key].(float64); ok {
		return int64(v)
	}
	if v, ok := m[key].(json.Number); ok {
		n, _ := v.Int64()
		return n
	}
	if v, ok := m[key].(int64); ok {
		return v
	}
	return 0
}

func inputDuration(m map[string]any, key string, fallback time.Duration) time.Duration {
	if v, ok := m[key].(float64); ok {
		return time.Duration(int64(v)) * time.Microsecond
	}
	if v, ok := m[key].(json.Number); ok {
		n, _ := v.Int64()
		return time.Duration(n) * time.Microsecond
	}
	if v, ok := m[key].(int64); ok {
		return time.Duration(v) * time.Microsecond
	}
	return fallback
}

func bindPendingHold(inputs map[string]any, pending *handle.PendingRequest) {
	if pending == nil {
		return
	}
	if holdUntil := inputInt64(pending.Inputs, "holdUntil"); holdUntil != 0 {
		inputs["holdUntil"] = holdUntil
	}
}

func pendingHoldUntilCLI(p *handle.PendingRequest, h *handle.Handle) (time.Time, string) {
	if holdUntil := inputInt64(p.Inputs, "holdUntil"); holdUntil != 0 {
		return time.UnixMicro(holdUntil).UTC(), ""
	}
	if h != nil && !h.HoldUntil.IsZero() {
		return h.HoldUntil, p.RequestHash
	}
	return time.Time{}, ""
}

func inputBytes(m map[string]any, key string) []byte {
	if v, ok := m[key].(string); ok {
		return []byte(v)
	}
	if v, ok := m[key]; ok {
		b, _ := json.Marshal(v)
		return b
	}
	return nil
}

// resourceInputSupplied reports whether any resource addressing mode was
// selected, without resolving or validating it.
func resourceInputSupplied(cmd *urfave.Command) bool {
	return len(cmd.StringSlice("resource")) > 0 || cmd.IsSet("provider") || cmd.IsSet("source") || cmd.IsSet("item") ||
		cmd.IsSet("path") || strings.TrimSpace(cmd.String("path")) != ""
}

// sameResourceSelection compares resource membership between a retained
// request and a caller's current selection. Order is not request identity.
func sameResourceSelection(retained, supplied []string) bool {
	if len(retained) != len(supplied) {
		return false
	}
	left, right := slices.Clone(retained), slices.Clone(supplied)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(left, right)
}

func pendingAcquireRecovery(h *handle.Handle, path string) error {
	if h == nil || h.PendingRequest == nil || h.PendingRequest.Kind != "acquire" {
		return nil
	}
	p := h.PendingRequest
	return reason.New(reason.ReasonRecoveryRequired, "pending acquire requires exact recovery before this lifecycle action").
		With("operationId", p.OperationID).
		With("pendingPath", path).
		With("commitState", "not-committed").
		With("recoveryHint", fmt.Sprintf("rerun worklease acquire --handle <pendingPath> to replay operation %s exactly; substitute the separately reported pendingPath and do not change inputs", p.OperationID))
}

func pendingRecoveryHint(path string) string {
	if path == "" {
		return "use the existing lifecycle command with the original inputs to replay the retained request exactly"
	}
	h, err := handle.Read(path)
	if err != nil || h.PendingRequest == nil {
		return "use the existing lifecycle command with the original inputs to replay the retained request exactly"
	}
	kind := h.PendingRequest.Kind
	if kind == "operations/begin" {
		kind = "exec"
	}
	return fmt.Sprintf("rerun worklease %s --handle <pendingPath> with the original inputs to replay operation %s exactly; substitute the separately reported pendingPath", kind, h.PendingRequest.OperationID)
}

func mutationFailure(err error, claim, op, path string) error {
	if err == nil {
		return nil
	}
	if e := reason.As(err); e != nil {
		// Contention responses contain the holder's claimId. Keep the generated
		// identifier for the failed request, but name it explicitly so it cannot
		// be mistaken for the holder.
		if e.Reason == reason.ReasonAlreadyClaimed || e.Details["holder"] != nil {
			e.With("requestClaimId", claim)
		} else {
			e.With("claimId", claim)
		}
		e.With("operationId", op)
		// A selected handle path is not evidence that a request was staged.
		if h, readErr := handle.Read(path); readErr == nil && h.PendingRequest != nil {
			e.With("pendingPath", path)
		} else {
			delete(e.Details, "pendingPath")
		}
		// A guard that already committed its started intent reports its own
		// commit state; only classify errors that have not been classified.
		if _, classified := e.Details["commitState"]; !classified {
			state := "not-committed"
			if !isDefinitiveNoCommit(err) {
				state = "unknown"
			}
			e.With("commitState", state)
		}
		if _, hinted := e.Details["recoveryHint"]; !hinted {
			if h, readErr := handle.Read(path); readErr == nil && h.PendingRequest != nil {
				e.With("recoveryHint", pendingRecoveryHint(path))
			}
		}
	}
	return err
}

func isDefinitiveNoCommit(err error) bool { return reason.DefinitiveNoCommit(err) }

func committedHandleFailure(err error, receipt lease.Receipt, path, claim, op string) error {
	e := reason.New(reason.ReasonHandleWriteFailed, "claim committed but handle could not be updated").With("claimId", claim).With("operationId", op).With("commitState", "committed").With("pendingPath", path)
	if receipt.OperationID != "" {
		e.With("receipt", receipt)
	}
	return e
}

func clearPending(path string, h *handle.Handle, locks ...*handle.Lock) {
	if h != nil && h.SchemaVersion == handle.RemoteSchemaVersion {
		return
	}
	if len(locks) > 0 && locks[0] != nil {
		_ = locks[0].ClearPending(path, h)
		return
	}
	_ = handle.ClearPending(path, h)
}

// recoverPendingMutation replays only the exact request retained in a handle.
// It never constructs a new operation or deadline.
func recoverPendingMutation(ctx context.Context, svc commandAuthority, c lease.Credentials, path string, h *handle.Handle, kind string, currentHash string, locks ...*handle.Lock) (lease.Receipt, bool, error) {
	if h == nil || h.SchemaVersion == handle.RemoteSchemaVersion || h.State != "pending" {
		return lease.Receipt{}, false, nil
	}
	p := h.PendingRequest
	if p == nil || p.Kind != kind {
		return lease.Receipt{}, true, reason.New(reason.ReasonOperationRequestMismatch, "pending request differs")
	}
	if p.RequestHash != currentHash {
		return lease.Receipt{}, true, reason.New(reason.ReasonOperationRequestMismatch, "pending request differs")
	}
	var r lease.Receipt
	var err error
	switch kind {
	case "heartbeat":
		holdUntil, legacyHash := pendingHoldUntilCLI(p, h)
		r, err = svc.Heartbeat(ctx, c, lease.Renew{OperationID: p.OperationID, TTL: inputDuration(p.Inputs, "ttl", 0), RequestNotAfter: p.RequestNotAfter, HoldUntil: holdUntil, LegacyRequestHash: legacyHash})
	case "checkpoint":
		holdUntil, legacyHash := pendingHoldUntilCLI(p, h)
		r, err = svc.Checkpoint(ctx, c, lease.CheckpointRequest{OperationID: p.OperationID, TTL: inputDuration(p.Inputs, "ttl", 0), Data: inputBytes(p.Inputs, "checkpoint"), RequestNotAfter: p.RequestNotAfter, HoldUntil: holdUntil, LegacyRequestHash: legacyHash})
	case "release":
		r, err = svc.Release(ctx, c, lease.ReleaseRequest{OperationID: p.OperationID, Reason: inputString(p.Inputs, "reason"), RequestNotAfter: p.RequestNotAfter})
	default:
		return lease.Receipt{}, true, reason.New(reason.ReasonOperationRequestMismatch, "pending request cannot be replayed here")
	}
	if err != nil {
		if isDefinitiveNoCommit(err) {
			clearPending(path, h, locks...)
		}
		return lease.Receipt{}, true, mutationFailure(err, c.ClaimID, p.OperationID, path)
	}
	return r, true, nil
}

func requestHashCLI(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func finishHandleMutation(path string, h *handle.Handle, r lease.Receipt, locks ...*handle.Lock) error {
	if h == nil || h.SchemaVersion == handle.RemoteSchemaVersion {
		return nil
	}
	h.State = "ready"
	h.PendingRequest = nil
	if r.Revision > h.Revision {
		h.Revision = r.Revision
	}
	if v, ok := r.Result["expiresAt"].(string); ok {
		if t, e := time.Parse(time.RFC3339Nano, v); e == nil {
			h.ExpiresAt = t
		}
	}
	if len(locks) > 0 && locks[0] != nil {
		return locks[0].Write(path, *h)
	}
	return handle.Write(path, *h)
}

func removeMutatedHandle(path string, lk *handle.Lock) error {
	if lk != nil {
		return lk.Remove(path)
	}
	return handle.Remove(path)
}

func lockForPath(locks []*handle.Lock, path string) *handle.Lock {
	for _, lock := range locks {
		if lock != nil && lock.Matches(path) {
			return lock
		}
	}
	return nil
}

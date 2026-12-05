package lease

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"time"

	"github.com/brettinternet/worklease/internal/reason"
	"github.com/brettinternet/worklease/internal/store"
)

func (s *Service) ReplayOperation(ctx context.Context, creds Credentials, id, kind string, requestHashes ...string) (Receipt, bool, error) {
	requestHash := ""
	if len(requestHashes) > 0 {
		requestHash = requestHashes[0]
	}
	if err := validateOperationID(id); err != nil {
		return Receipt{}, false, err
	}
	if kind != "exec" && kind != "replace-file" {
		return Receipt{}, false, reason.Invalid("unsupported operation kind")
	}
	if s == nil || s.st == nil || s.st.Empty() || s.st.AuthorityID() == "" {
		return Receipt{}, false, reason.New(reason.ReasonStorageFailure, "authority is not available")
	}
	now := s.clock.Now()
	var out Receipt
	found := false
	err := s.st.Read(ctx, func(tx *store.Tx) error {
		if err := s.authorizeRemote(tx, creds.Actor, "write"); err != nil {
			return err
		}
		var op operationRow
		ok, err := readOperation(tx, creds.ClaimID, id, &op)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		found = true
		if op.Kind != kind {
			return reason.New(reason.ReasonOperationRequestMismatch, "operation kind differs from the recorded operation")
		}
		if subtle.ConstantTimeCompare([]byte(op.TokenHash), []byte(hashToken(creds.Token))) != 1 {
			return reason.New(reason.ReasonInvalidToken, "credential is invalid")
		}
		if op.Remote && (creds.Actor == nil || creds.Actor.InstallationID != op.InstallationID) {
			return reason.New(reason.ReasonAuthorizationDenied, "operation belongs to another installation")
		}
		effective, err := s.effectiveNow(tx, now)
		if err != nil {
			return err
		}
		if requestHash == "" {
			return reason.New(reason.ReasonOperationRequestMismatch, "exact operation request hash is required for replay")
		}
		if err := replayOperation(op, requestHash, effective); err != nil {
			return err
		}
		_, err = receiptFromOperation(op, true, &out)
		return err
	})
	return out, found, err
}

// OperationRequestHash returns the canonical digest persisted for a guarded
// operation intent. Clients use it when durably recording a pending lifecycle request.
func OperationRequestHash(kind, authority, claim string, request map[string]any, ttl time.Duration, deadline time.Time) (string, error) {
	return checkedRequestHash(map[string]any{"kind": kind, "authorityId": authority, "claimId": claim, "request": request, "ttl": ttl.Microseconds(), "requestNotAfter": deadline.UTC().UnixMicro()})
}

// RunGuardedOperation first commits the started intent, then executes its local
// effect and records completion in a second serialized authority transaction.
// This makes intent observable before effects while keeping authorization,
// replacement, and completion in one completing transaction.
//
// onStarted, when non-nil, is invoked once the started intent has committed
// and before the effect runs, so adapters can distinguish a pre-dispatch
// failure from one that leaves a started operation behind.
func (s *Service) RunGuardedOperation(ctx context.Context, creds Credentials, op OperationIntent, onStarted func(), effect func(ClaimView) (map[string]any, error)) (Receipt, error) {
	if effect == nil {
		return Receipt{}, reason.Invalid("guarded operation effect is required")
	}
	started, err := s.BeginOperation(ctx, creds, op)
	if err != nil {
		return Receipt{}, err
	}
	if started.Completed && started.Receipt != nil {
		return *started.Receipt, nil
	}
	if onStarted != nil {
		onStarted()
	}
	creds.Revision = started.Revision
	now := s.clock.Now()
	var out Receipt
	var operationErr error
	err = s.st.WriteAt(ctx, now, func(tx *store.Tx) error {
		effective, err := s.effectiveRemoteNow(tx, creds.Actor, "write", now)
		if err != nil {
			return err
		}
		var row claimRow
		ok, err := readClaim(tx, creds.ClaimID, &row)
		if err != nil {
			return err
		}
		if !ok {
			return reason.New(reason.ReasonStaleClaim, "claim is not current")
		}
		if err = s.authorize(row, creds, effective.UnixMicro(), true); err != nil {
			return err
		}
		if unknown, err := unresolvedForResourcesExcept(tx, row.Resources, row.ClaimID); err != nil {
			return err
		} else if len(unknown) > 0 {
			return reason.New(reason.ReasonUnknownOutcomePending, "a predecessor operation has unknown outcome").With("operations", unknown)
		}
		var recorded operationRow
		found, err := readOperation(tx, row.ClaimID, op.OperationID, &recorded)
		if err != nil {
			return err
		}
		if !found || recorded.State != "started" || recorded.RequestHash != started.RequestHash {
			return reason.New(reason.ReasonOperationNotFound, "started operation was not found")
		}
		view, err := row.view(s.st.AuthorityID(), effective.UnixMicro())
		if err != nil {
			return err
		}
		result, effectErr := effect(view)
		if effectErr != nil {
			if isUncertainGuardError(effectErr) {
				operationErr = effectErr
				return nil
			}
			if result == nil {
				result = map[string]any{}
			}
			result["ok"], result["error"] = false, effectErr.Error()
			completed, completeErr := s.completeGuardedInTx(ctx, tx, row, op, started.RequestHash, op.RequestNotAfter, effective, row.Revision, result)
			if completeErr != nil {
				return completeErr
			}
			out = completed
			operationErr = effectErr
			return nil
		}
		out, err = s.completeGuardedInTx(ctx, tx, row, op, started.RequestHash, op.RequestNotAfter, effective, row.Revision, result)
		return err
	})
	if err != nil {
		return Receipt{}, err
	}
	if operationErr != nil {
		return out, operationErr
	}
	return out, nil
}

func isUncertainGuardError(err error) bool {
	e := reason.As(err)
	if e == nil {
		return true
	}
	switch e.Reason {
	case reason.ReasonUnknownOutcome, reason.ReasonOwnershipLost, reason.ReasonStorageFailure, reason.ReasonChildTimeout, reason.ReasonInterrupted:
		return true
	default:
		return false
	}
}

func (s *Service) completeGuardedInTx(ctx context.Context, tx *store.Tx, row claimRow, op OperationIntent, hash string, deadline, effective time.Time, startedRevision int64, result map[string]any) (Receipt, error) {
	if result == nil {
		result = map[string]any{}
	}
	rev := startedRevision + 1
	kind := op.Kind + "-completed"
	if op.Kind == "replace-file" {
		kind = "replace-completed"
	}
	event := store.Event{At: effective, Kind: kind, ClaimID: row.ClaimID, Resources: row.Resources, OperationID: op.OperationID, Revision: &rev, AgentID: row.AgentID, Detail: publicReceiptDetail(result)}
	if row.Remote {
		event.InstallationID, event.RestoreID, event.Remote = row.InstallationID, row.RestoreID, true
	}
	seq, err := tx.AppendEvent(event)
	if err != nil {
		return Receipt{}, storage(err)
	}
	result["revision"] = rev
	encoded, _ := json.Marshal(result)
	if _, err := tx.ExecContext(ctx, `UPDATE claims SET revision=? WHERE claim_id=?`, rev, row.ClaimID); err != nil {
		return Receipt{}, storage(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE operations SET state='completed',receipt=?,completed_at=?,completed_seq=? WHERE claim_id=? AND operation_id=?`, string(encoded), effective.UnixMicro(), seq, row.ClaimID, op.OperationID); err != nil {
		return Receipt{}, storage(err)
	}
	return Receipt{OperationID: op.OperationID, ClaimID: row.ClaimID, Kind: op.Kind, RequestHash: hash, Revision: rev, Committed: true, Result: result}, nil
}

func (s *Service) BeginOperation(ctx context.Context, creds Credentials, op OperationIntent) (Started, error) {
	if err := validateOperationID(op.OperationID); err != nil {
		return Started{}, err
	}
	if op.Kind != "exec" && op.Kind != "replace-file" {
		return Started{}, reason.Invalid("unsupported operation kind")
	}
	now := s.clock.Now()
	deadline := op.RequestNotAfter
	if err := validateRequestWindow(deadline, now); err != nil {
		return Started{}, err
	}
	ttl := op.TTL
	if ttl == 0 {
		ttl = s.defaults.TTL
	}
	if err := validateTTL(ttl); err != nil {
		return Started{}, err
	}
	intent := map[string]any{"kind": op.Kind, "authorityId": s.st.AuthorityID(), "claimId": creds.ClaimID, "request": op.Request, "ttl": ttl.Microseconds(), "requestNotAfter": deadline.UTC().UnixMicro()}
	if creds.Actor != nil {
		intent["protocolVersion"], intent["expectedRestoreId"] = "worklease-http/1", creds.Actor.ExpectedRestoreID
	}
	var hash string
	if creds.Actor == nil {
		var err error
		hash, err = checkedRequestHash(intent)
		if err != nil {
			return Started{}, err
		}
		if op.RequestHash != "" && op.RequestHash != hash {
			return Started{}, reason.New(reason.ReasonOperationRequestMismatch, "supplied request hash does not match operation intent")
		}
	}
	var started Started
	err := s.st.WriteAt(ctx, now, func(tx *store.Tx) error {
		effective, e := s.effectiveRemoteNow(tx, creds.Actor, "write", now)
		if e != nil {
			return e
		}
		if creds.Actor != nil {
			intent["installationId"] = creds.Actor.InstallationID
			var hashErr error
			hash, hashErr = checkedRequestHash(intent)
			if hashErr != nil {
				return hashErr
			}
			if op.RequestHash != "" && op.RequestHash != hash {
				return reason.New(reason.ReasonOperationRequestMismatch, "supplied request hash does not match operation intent")
			}
		}
		// Replay belongs to the original authenticated epoch and must be
		// resolved before current-claim or revision authorization.
		var existing operationRow
		found, e := readOperation(tx, creds.ClaimID, op.OperationID, &existing)
		if e != nil {
			return e
		}
		if found {
			if subtle.ConstantTimeCompare([]byte(existing.TokenHash), []byte(hashToken(creds.Token))) != 1 {
				return reason.New(reason.ReasonInvalidToken, "credential is invalid")
			}
			if existing.Remote && (creds.Actor == nil || creds.Actor.InstallationID != existing.InstallationID) {
				return reason.New(reason.ReasonAuthorizationDenied, "operation belongs to another installation")
			}
			if e := replayOperation(existing, hash, effective); e != nil {
				return e
			}
			receipt, e := receiptFromOperation(existing, true, nil)
			if e != nil {
				return e
			}
			started = Started{OperationID: existing.OperationID, ClaimID: existing.ClaimID, Kind: existing.Kind, Revision: receipt.Revision, RequestHash: existing.RequestHash, Completed: true, Receipt: &receipt}
			return nil
		}
		var row claimRow
		ok, e := readClaim(tx, creds.ClaimID, &row)
		if e != nil {
			return e
		}
		if !ok {
			return reason.New(reason.ReasonStaleClaim, "claim is not current")
		}
		if e = s.authorize(row, creds, effective.UnixMicro(), true); e != nil {
			return e
		}
		if unknown, e := unresolvedForResourcesExcept(tx, row.Resources, row.ClaimID); e != nil {
			return e
		} else if len(unknown) > 0 {
			return reason.New(reason.ReasonUnknownOutcomePending, "a predecessor operation has unknown outcome").With("operations", unknown)
		}
		if pending, _ := hasStarted(tx, row.ClaimID); pending {
			return reason.New(reason.ReasonOperationInProgress, "a guarded operation is in progress")
		}
		if creds.Actor != nil {
			mode, _, e := recoveryMode(tx)
			if e != nil {
				return e
			}
			if mode {
				return reason.New(reason.ReasonRecoveryClosed, "new operation starts are closed during recovery")
			}
		}
		expires, e := extensionExpiry(row, effective.UnixMicro(), ttl, time.Time{})
		if e != nil {
			return e
		}
		rev := row.Revision + 1
		event := store.Event{At: effective, Kind: guardEventKind(op.Kind, "started"), ClaimID: row.ClaimID, Resources: row.Resources, OperationID: op.OperationID, Revision: &rev, AgentID: row.AgentID}
		if row.Remote {
			event.InstallationID, event.RestoreID, event.Remote = row.InstallationID, row.RestoreID, true
		}
		seq, e := tx.AppendEvent(event)
		if e != nil {
			return storage(e)
		}
		if _, e := tx.ExecContext(ctx, `UPDATE claims SET revision=?,ttl_us=?,heartbeat_at=?,expires_at=? WHERE claim_id=?`, rev, ttl.Microseconds(), effective.UnixMicro(), expires, row.ClaimID); e != nil {
			return storage(e)
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO operations(claim_id,operation_id,kind,request_hash,request_not_after,expected_revision,state,started_at,started_seq,installation_id,restore_id,remote) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, row.ClaimID, op.OperationID, op.Kind, hash, deadline.UnixMicro(), row.Revision, "started", effective.UnixMicro(), seq, nullString(row.InstallationID), nullString(row.RestoreID), boolInt(row.Remote)); e != nil {
			return storage(e)
		}
		started = Started{OperationID: op.OperationID, ClaimID: row.ClaimID, Kind: op.Kind, Revision: rev, RequestHash: hash}
		return nil
	})
	return started, err
}

// RenewOperation is the guard-owned renewal path. It advances the same
// claim revision without creating a second lifecycle operation row.
func (s *Service) RenewOperation(ctx context.Context, creds Credentials, id string, ttl time.Duration) (Receipt, error) {
	if err := validateOperationID(id); err != nil {
		return Receipt{}, err
	}
	if ttl == 0 {
		ttl = s.defaults.TTL
	}
	if err := validateTTL(ttl); err != nil {
		return Receipt{}, err
	}
	now := s.clock.Now()
	var out Receipt
	err := s.st.WriteAt(ctx, now, func(tx *store.Tx) error {
		effective, err := s.effectiveRemoteNow(tx, creds.Actor, "write", now)
		if err != nil {
			return err
		}
		var row claimRow
		ok, err := readClaim(tx, creds.ClaimID, &row)
		if err != nil {
			return err
		}
		if !ok {
			return reason.New(reason.ReasonStaleClaim, "claim is not current")
		}
		if err := s.authorize(row, creds, effective.UnixMicro(), true); err != nil {
			return err
		}
		var op operationRow
		found, err := readOperation(tx, row.ClaimID, id, &op)
		if err != nil {
			return err
		}
		if !found || op.State != "started" {
			return reason.New(reason.ReasonOperationNotFound, "started operation was not found")
		}
		rev := row.Revision + 1
		expires, err := extensionExpiry(row, effective.UnixMicro(), ttl, time.Time{})
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE claims SET revision=?,ttl_us=?,heartbeat_at=?,expires_at=? WHERE claim_id=?`, rev, ttl.Microseconds(), effective.UnixMicro(), expires, row.ClaimID); err != nil {
			return storage(err)
		}
		event := store.Event{At: effective, Kind: "renewed", ClaimID: row.ClaimID, Resources: row.Resources, OperationID: id, Revision: &rev, AgentID: row.AgentID}
		if row.Remote {
			event.InstallationID, event.RestoreID, event.Remote = row.InstallationID, row.RestoreID, true
		}
		seq, err := tx.AppendEvent(event)
		if err != nil {
			return storage(err)
		}
		_ = seq
		out = Receipt{OperationID: id, ClaimID: row.ClaimID, Kind: op.Kind, RequestHash: op.RequestHash, Revision: rev, Committed: true, Result: map[string]any{"revision": rev, "expiresAt": formatMicros(expires)}}
		return nil
	})
	return out, err
}

func (s *Service) CompleteOperation(ctx context.Context, creds Credentials, id string, receipt map[string]any) (Receipt, error) {
	if err := validateOperationID(id); err != nil {
		return Receipt{}, err
	}
	now := s.clock.Now()
	var out Receipt
	err := s.st.WriteAt(ctx, now, func(tx *store.Tx) error {
		effective, e := s.effectiveRemoteNow(tx, creds.Actor, "write", now)
		if e != nil {
			return e
		}
		var op operationRow
		found, e := readOperation(tx, creds.ClaimID, id, &op)
		if e != nil {
			return e
		}
		if !found {
			return reason.New(reason.ReasonOperationNotFound, "operation was not found")
		}
		if subtle.ConstantTimeCompare([]byte(op.TokenHash), []byte(hashToken(creds.Token))) != 1 {
			return reason.New(reason.ReasonInvalidToken, "credential is invalid")
		}
		if op.Remote && (creds.Actor == nil || creds.Actor.InstallationID != op.InstallationID) {
			return reason.New(reason.ReasonAuthorizationDenied, "operation belongs to another installation")
		}
		if op.State != "started" {
			if effective.UnixMicro() >= op.RequestNotAfter {
				return reason.New(reason.ReasonReplayExpired, "request replay deadline has passed")
			}
			_, err := receiptFromOperation(op, true, &out)
			return err
		}
		var row claimRow
		ok, e := readClaim(tx, creds.ClaimID, &row)
		if e != nil {
			return e
		}
		if !ok {
			return reason.New(reason.ReasonUnknownOutcome, "operation outcome is unresolved")
		}
		if e = s.authorize(row, creds, effective.UnixMicro(), true); e != nil {
			return e
		}
		rev := row.Revision + 1
		kind := guardEventKind(op.Kind, "completed")
		event := store.Event{At: effective, Kind: kind, ClaimID: row.ClaimID, Resources: row.Resources, OperationID: id, Revision: &rev, AgentID: row.AgentID, Detail: publicReceiptDetail(receipt)}
		if row.Remote {
			event.InstallationID, event.RestoreID, event.Remote = row.InstallationID, row.RestoreID, true
		}
		seq, e := tx.AppendEvent(event)
		if e != nil {
			return storage(e)
		}
		storedReceipt := make(map[string]any, len(receipt)+1)
		for key, value := range receipt {
			storedReceipt[key] = value
		}
		storedReceipt["revision"] = rev
		encoded, _ := json.Marshal(storedReceipt)
		if _, e := tx.ExecContext(ctx, `UPDATE claims SET revision=? WHERE claim_id=?`, rev, row.ClaimID); e != nil {
			return storage(e)
		}
		if _, e := tx.ExecContext(ctx, `UPDATE operations SET state='completed',receipt=?,completed_at=?,completed_seq=? WHERE claim_id=? AND operation_id=?`, string(encoded), effective.UnixMicro(), seq, row.ClaimID, id); e != nil {
			return storage(e)
		}
		out = Receipt{OperationID: id, ClaimID: row.ClaimID, Kind: op.Kind, RequestHash: op.RequestHash, Revision: rev, Committed: true, Result: storedReceipt}
		return nil
	})
	return out, err
}

func guardEventKind(kind, state string) string {
	if kind == "replace-file" {
		kind = "replace"
	}
	return kind + "-" + state
}

package lease

import (
	"context"
	"crypto/subtle"
	"strings"
	"time"

	"github.com/brettinternet/worklease/internal/reason"
	"github.com/brettinternet/worklease/internal/store"
)

func (s *Service) Heartbeat(ctx context.Context, creds Credentials, req Renew) (Receipt, error) {
	ttl := req.TTL
	if ttl == 0 {
		ttl = s.defaults.TTL
	}
	if err := validateTTL(ttl); err != nil {
		return Receipt{}, err
	}
	if req.OperationID == "" || !validID(req.OperationID) {
		return Receipt{}, reason.Invalid("operation ID must be 32 lowercase hex characters")
	}
	now := s.clock.Now()
	if err := validateRequestWindow(req.RequestNotAfter, now); err != nil {
		return Receipt{}, err
	}
	deadline := req.RequestNotAfter
	intent := map[string]any{"kind": "heartbeat", "authorityId": s.st.AuthorityID(), "claimId": creds.ClaimID, "ttl": ttl.Microseconds(), "requestNotAfter": deadline.UTC().UnixMicro()}
	if creds.Actor != nil {
		intent["expectedRestoreId"], intent["installationId"] = creds.Actor.ExpectedRestoreID, creds.Actor.InstallationID
	}
	var hash string
	if creds.Actor == nil {
		hash = lifecycleRequestHash(intent, req.HoldUntil)
	}
	var receipt Receipt
	var err error
	err = s.st.WriteAt(ctx, now, func(tx *store.Tx) error {
		effective, e := s.effectiveRemoteNow(tx, creds.Actor, "write", now)
		if e != nil {
			return e
		}
		legacyHash := req.LegacyRequestHash
		if creds.Actor != nil {
			if !req.HoldUntil.IsZero() || req.LegacyRequestHash != "" {
				return reason.Invalid("remote heartbeat contains local-only fields")
			}
			intent["installationId"] = creds.Actor.InstallationID
			intent["protocolVersion"] = "worklease-http/1"
			hash = lifecycleRequestHash(intent, time.Time{})
			legacyHash = ""
		}
		receipt, err = s.mutateCurrent(tx, creds, req.OperationID, "heartbeat", hash, legacyHash, deadline, effective, func(row claimRow, rev int64) (map[string]any, error) {
			if pending, _ := hasStarted(tx, row.ClaimID); pending {
				return nil, reason.New(reason.ReasonOperationInProgress, "a guarded operation is in progress")
			}
			expires, e := extensionExpiry(row, effective.UnixMicro(), ttl, req.HoldUntil)
			if e != nil {
				return nil, e
			}
			if _, e := tx.ExecContext(ctx, `UPDATE claims SET revision=?,ttl_us=?,heartbeat_at=?,expires_at=? WHERE claim_id=?`, rev, ttl.Microseconds(), effective.UnixMicro(), expires, row.ClaimID); e != nil {
				return nil, storage(e)
			}
			return map[string]any{"revision": rev, "expiresAt": formatMicros(expires)}, nil
		})
		return err
	})
	return receipt, err
}

// ValidateCheckpoint canonicalizes and validates checkpoint data without mutating authority state.
// Adapters use it before persisting a pending mutation so rejected input cannot strand a handle.
func ValidateCheckpoint(data []byte, activeToken string) ([]byte, error) {
	if len(data) == 0 || len(data) > maxCheckpoint {
		return nil, reason.Invalid("checkpoint must be canonical JSON no larger than 8 KiB")
	}
	canonical, err := strictCheckpoint(data)
	if err != nil {
		return nil, reason.Invalid("checkpoint must be strict JSON without duplicate or credential-like fields")
	}
	if len(activeToken) == 64 && strings.Contains(string(canonical), activeToken) {
		return nil, reason.Invalid("checkpoint must not contain the active credential")
	}
	if len(canonical) > maxCheckpoint {
		return nil, reason.Invalid("checkpoint exceeds 8 KiB")
	}
	return canonical, nil
}

func (s *Service) Checkpoint(ctx context.Context, creds Credentials, req CheckpointRequest) (Receipt, error) {
	canonical, err := ValidateCheckpoint(req.Data, creds.Token)
	if err != nil {
		return Receipt{}, err
	}
	ttl := req.TTL
	if ttl == 0 {
		ttl = s.defaults.TTL
	}
	if err := validateTTL(ttl); err != nil {
		return Receipt{}, err
	}
	if req.OperationID == "" || !validID(req.OperationID) {
		return Receipt{}, reason.Invalid("operation ID must be 32 lowercase hex characters")
	}
	now := s.clock.Now()
	if err := validateRequestWindow(req.RequestNotAfter, now); err != nil {
		return Receipt{}, err
	}
	deadline := req.RequestNotAfter
	var hash string
	if creds.Actor == nil {
		hash, err = CheckpointRequestHash(s.st.AuthorityID(), creds.ClaimID, canonical, ttl, deadline, req.HoldUntil, nil)
		if err != nil {
			return Receipt{}, err
		}
	}
	var receipt Receipt
	err = s.st.WriteAt(ctx, now, func(tx *store.Tx) error {
		effective, e := s.effectiveRemoteNow(tx, creds.Actor, "write", now)
		if e != nil {
			return e
		}
		legacyHash := req.LegacyRequestHash
		if creds.Actor != nil {
			if !req.HoldUntil.IsZero() || req.LegacyRequestHash != "" {
				return reason.Invalid("remote checkpoint contains local-only fields")
			}
			hash, e = CheckpointRequestHash(s.st.AuthorityID(), creds.ClaimID, canonical, ttl, deadline, time.Time{}, creds.Actor)
			if e != nil {
				return e
			}
			legacyHash = ""
		}
		receipt, e = s.mutateCurrent(tx, creds, req.OperationID, "checkpoint", hash, legacyHash, deadline, effective, func(row claimRow, rev int64) (map[string]any, error) {
			if pending, _ := hasStarted(tx, row.ClaimID); pending {
				return nil, reason.New(reason.ReasonOperationInProgress, "a guarded operation is in progress")
			}
			expires, e := extensionExpiry(row, effective.UnixMicro(), ttl, req.HoldUntil)
			if e != nil {
				return nil, e
			}
			if _, e := tx.ExecContext(ctx, `UPDATE claims SET revision=?,ttl_us=?,heartbeat_at=?,expires_at=?,checkpoint=? WHERE claim_id=?`, rev, ttl.Microseconds(), effective.UnixMicro(), expires, string(canonical), row.ClaimID); e != nil {
				return nil, storage(e)
			}
			return map[string]any{"revision": rev, "expiresAt": formatMicros(expires), "checkpointed": true}, nil
		})
		return e
	})
	return receipt, err
}

func (s *Service) Release(ctx context.Context, creds Credentials, req ReleaseRequest) (Receipt, error) {
	reasonText := strings.TrimSpace(req.Reason)
	if reasonText == "" {
		reasonText = "released"
	}
	if err := validatePublicText("release reason", reasonText); err != nil {
		return Receipt{}, err
	}
	if creds.Token != "" && strings.Contains(reasonText, creds.Token) {
		return Receipt{}, reason.Invalid("release reason must not contain the active credential")
	}
	if req.OperationID == "" || !validID(req.OperationID) {
		return Receipt{}, reason.Invalid("operation ID must be 32 lowercase hex characters")
	}
	now := s.clock.Now()
	if err := validateRequestWindow(req.RequestNotAfter, now); err != nil {
		return Receipt{}, err
	}
	deadline := req.RequestNotAfter
	intent := map[string]any{"kind": "release", "authorityId": s.st.AuthorityID(), "claimId": creds.ClaimID, "reason": reasonText, "requestNotAfter": deadline.UTC().UnixMicro()}
	if creds.Actor != nil {
		intent["expectedRestoreId"], intent["installationId"] = creds.Actor.ExpectedRestoreID, creds.Actor.InstallationID
	}
	var hash string
	if creds.Actor == nil {
		hash = requestHash(intent)
	}
	var receipt Receipt
	err := s.st.WriteAt(ctx, now, func(tx *store.Tx) error {
		effective, err := s.effectiveRemoteNow(tx, creds.Actor, "write", now)
		if err != nil {
			return err
		}
		if creds.Actor != nil {
			intent["installationId"] = creds.Actor.InstallationID
			intent["protocolVersion"] = "worklease-http/1"
			hash = requestHash(intent)
		}
		receipt, err = s.mutateCurrent(tx, creds, req.OperationID, "release", hash, "", deadline, effective, func(row claimRow, rev int64) (map[string]any, error) {
			pending, _ := hasStarted(tx, row.ClaimID)
			if pending {
				return nil, reason.New(reason.ReasonOperationInProgress, "a guarded operation is in progress")
			}
			return s.releaseInTx(tx, row, effective, rev, req.OperationID, reasonText, hash)
		})
		return err
	})
	return receipt, err
}

func (s *Service) Transfer(ctx context.Context, creds Credentials, req TransferRequest) (Grant, error) {
	if !validID(req.SuccessorClaimID) {
		return Grant{}, reason.Invalid("successor claim ID must be 32 lowercase hex characters")
	}
	if err := validateToken(req.SuccessorToken); err != nil {
		return Grant{}, err
	}
	if req.OperationID == "" || !validID(req.OperationID) {
		return Grant{}, reason.Invalid("operation ID must be 32 lowercase hex characters")
	}
	ttl := req.TTL
	if ttl == 0 {
		ttl = s.defaults.TTL
	}
	if err := validateTTL(ttl); err != nil {
		return Grant{}, err
	}
	if strings.TrimSpace(req.ToAgent) == "" || strings.TrimSpace(req.ToSession) == "" {
		return Grant{}, reason.Invalid("successor identity is required")
	}
	if err := validateIdentity("successor agent ID", req.ToAgent); err != nil {
		return Grant{}, err
	}
	if err := validateIdentity("successor session ID", req.ToSession); err != nil {
		return Grant{}, err
	}
	if req.ToWorkKey != "" {
		if err := validatePublicText("successor work key", req.ToWorkKey); err != nil {
			return Grant{}, err
		}
	}
	now := s.clock.Now()
	if err := validateRequestWindow(req.RequestNotAfter, now); err != nil {
		return Grant{}, err
	}
	deadline := req.RequestNotAfter
	intent := map[string]any{"kind": "transfer", "authorityId": s.st.AuthorityID(), "claimId": creds.ClaimID, "successorClaimId": req.SuccessorClaimID, "toAgent": req.ToAgent, "toSession": req.ToSession, "toWorkKey": req.ToWorkKey, "ttl": ttl.Microseconds(), "requestNotAfter": deadline.UTC().UnixMicro()}
	if creds.Actor != nil {
		intent["expectedRestoreId"], intent["installationId"] = creds.Actor.ExpectedRestoreID, creds.Actor.InstallationID
	}
	var hash string
	if creds.Actor == nil {
		hash = requestHash(intent)
	}
	var grant Grant
	err := s.st.WriteAt(ctx, now, func(tx *store.Tx) error {
		effective, err := s.effectiveRemoteNow(tx, creds.Actor, "write", now)
		if err != nil {
			return err
		}
		if creds.Actor != nil {
			intent["installationId"] = creds.Actor.InstallationID
			intent["protocolVersion"] = "worklease-http/1"
			hash = requestHash(intent)
		}
		var existing operationRow
		if found, e := readOperation(tx, creds.ClaimID, req.OperationID, &existing); e != nil {
			return e
		} else if found {
			var successorHash string
			if e := tx.QueryRowContext(ctx, `SELECT token_hash FROM epochs WHERE claim_id=?`, req.SuccessorClaimID).Scan(&successorHash); e != nil {
				return storage(e)
			}
			if subtle.ConstantTimeCompare([]byte(successorHash), []byte(hashToken(req.SuccessorToken))) != 1 {
				return reason.New(reason.ReasonOperationRequestMismatch, "successor credential differs from the recorded transfer")
			}
		}
		receipt, err := s.mutateCurrent(tx, creds, req.OperationID, "transfer", hash, "", deadline, effective, func(row claimRow, rev int64) (map[string]any, error) {
			pending, _ := hasStarted(tx, row.ClaimID)
			if pending {
				return nil, reason.New(reason.ReasonOperationInProgress, "a guarded operation is in progress")
			}
			if req.SuccessorClaimID == row.ClaimID {
				return nil, reason.Invalid("successor claim must differ from predecessor")
			}
			expires, err := extensionExpiry(row, effective.UnixMicro(), ttl, time.Time{})
			if err != nil {
				return nil, err
			}
			successorHash := hashToken(req.SuccessorToken)
			if _, err := tx.ExecContext(ctx, `INSERT INTO claims(claim_id,token_hash,revision,agent_id,session_id,work_key,guarantee,local_replace_allowed,acquired_at,ttl_us,heartbeat_at,expires_at,checkpoint,admitted_ttl_us,admitted_hold_until,installation_id,restore_id,remote) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, req.SuccessorClaimID, successorHash, 1, req.ToAgent, req.ToSession, req.ToWorkKey, row.Guarantee, row.LocalReplaceAllowed, effective.UnixMicro(), ttl.Microseconds(), effective.UnixMicro(), expires, nullString(row.Checkpoint), nullInt(row.AdmittedTTL), nullInt(row.AdmittedHoldUntil), nullString(row.InstallationID), nullString(row.RestoreID), boolInt(row.Remote)); err != nil {
				return nil, storage(err)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE claim_resources SET claim_id=? WHERE claim_id=?`, req.SuccessorClaimID, row.ClaimID); err != nil {
				return nil, storage(err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO epochs(claim_id,token_hash,agent_id,session_id,work_key,guarantee,local_replace_allowed,acquired_at,acquired_seq,checkpoint,admitted_ttl_us,admitted_hold_until,installation_id,restore_id,remote) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, req.SuccessorClaimID, successorHash, req.ToAgent, req.ToSession, req.ToWorkKey, row.Guarantee, row.LocalReplaceAllowed, effective.UnixMicro(), 0, nullString(row.Checkpoint), nullInt(row.AdmittedTTL), nullInt(row.AdmittedHoldUntil), nullString(row.InstallationID), nullString(row.RestoreID), boolInt(row.Remote)); err != nil {
				return nil, storage(err)
			}
			for i, r := range row.Resources {
				if _, err := tx.ExecContext(ctx, `INSERT INTO epoch_resources(claim_id,resource,position) VALUES(?,?,?)`, req.SuccessorClaimID, r, i); err != nil {
					return nil, storage(err)
				}
			}
			event := store.Event{At: effective, Kind: "transferred", ClaimID: row.ClaimID, Resources: row.Resources, OperationID: req.OperationID, Revision: &rev, AgentID: row.AgentID, Detail: map[string]any{"reason": "transferred"}}
			if row.Remote {
				event.InstallationID, event.RestoreID, event.Remote = row.InstallationID, row.RestoreID, true
			}
			seq, err := tx.AppendEvent(event)
			if err != nil {
				return nil, storage(err)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE epochs SET ended_at=?,ended_seq=?,ended_recorded_at=?,end_reason='transferred',final_revision=?,successor_claim_id=?,checkpoint=? WHERE claim_id=?`, effective.UnixMicro(), seq, effective.UnixMicro(), rev, req.SuccessorClaimID, nullString(row.Checkpoint), row.ClaimID); err != nil {
				return nil, storage(err)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE epochs SET acquired_seq=? WHERE claim_id=?`, seq, req.SuccessorClaimID); err != nil {
				return nil, storage(err)
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM claims WHERE claim_id=?`, row.ClaimID); err != nil {
				return nil, storage(err)
			}
			return map[string]any{"successorClaimId": req.SuccessorClaimID, "revision": int64(1), "expiresAt": formatMicros(expires), "resources": row.Resources, "_eventSeq": seq}, nil
		})
		if err == nil {
			var successor claimRow
			if current, readErr := readClaim(tx, req.SuccessorClaimID, &successor); readErr != nil {
				return readErr
			} else if current {
				grant = Grant{ClaimID: successor.ClaimID, Resources: successor.Resources, AgentID: successor.AgentID, SessionID: successor.SessionID, WorkKey: successor.WorkKey, Revision: successor.Revision, AcquiredAt: time.UnixMicro(successor.AcquiredAt).UTC(), ExpiresAt: time.UnixMicro(successor.ExpiresAt).UTC(), Guarantee: successor.Guarantee, AuthorityID: s.st.AuthorityID(), LocalReplaceAllowed: successor.LocalReplaceAllowed, Active: effective.UnixMicro() < successor.ExpiresAt, InstallationID: successor.InstallationID, RestoreID: successor.RestoreID, Receipt: receipt}
			} else {
				grant, err = grantFromClaimOrEpoch(tx, req.SuccessorClaimID, "", true, s.st.AuthorityID(), effective.UnixMicro())
				grant.Receipt = receipt
				grant.Active = false
			}
		}
		return err
	})
	return grant, err
}

func (s *Service) Verify(ctx context.Context, creds Credentials, expected []string) (Verification, error) {
	if s == nil || s.st == nil || s.st.Empty() || s.st.AuthorityID() == "" {
		return Verification{}, reason.New(reason.ReasonStorageFailure, "authority is not available")
	}
	var out Verification
	err := s.st.Read(ctx, func(tx *store.Tx) error {
		if e := s.authorizeRemote(tx, creds.Actor, "read"); e != nil {
			return e
		}
		var row claimRow
		ok, e := readClaim(tx, creds.ClaimID, &row)
		if e != nil {
			return e
		}
		if !ok {
			return reason.New(reason.ReasonVerifyFailed, "claim is not current").With("cause", reason.ReasonStaleClaim)
		}
		effective, e := s.effectiveNow(tx, s.clock.Now())
		if e != nil {
			return e
		}
		if e := s.authorize(row, creds, effective.UnixMicro(), false); e != nil {
			return reason.New(reason.ReasonVerifyFailed, "ownership verification failed").With("cause", reasonCode(e))
		}
		unknown, e := unresolvedForResources(tx, row.Resources)
		if e != nil {
			return e
		}
		if len(unknown) > 0 {
			out.UnknownOperations = unknown
			return reason.New(reason.ReasonUnknownOutcomePending, "a predecessor operation has unknown outcome")
		}
		if len(expected) > 0 && !containsResources(row.Resources, expected) {
			return reason.New(reason.ReasonVerifyFailed, "claim resources do not match").With("cause", "resource-mismatch")
		}
		v, e := row.view(s.st.AuthorityID(), effective.UnixMicro())
		if e != nil {
			return e
		}
		out.Claim = v
		return nil
	})
	return out, err
}

// ReplayOperation resolves a previously recorded guarded operation without
// consulting mutable filesystem state. It is used by idempotent guarded
// clients before validating paths that may have changed since the commit.

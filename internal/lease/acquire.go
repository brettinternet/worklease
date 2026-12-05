package lease

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"strings"
	"time"

	"github.com/brettinternet/worklease/internal/reason"
	"github.com/brettinternet/worklease/internal/store"
)

// beforeClaimResourceInsert is test-only fault injection used to prove that a
// failed member insert rolls the complete acquisition transaction back.
var beforeClaimResourceInsert func(int, string) error

func (s *Service) Acquire(ctx context.Context, req AcquireRequest) (Grant, error) {
	if req.Wait > 0 {
		deadline := s.clock.Monotonic() + req.Wait
		poll := req.PollInterval
		if poll <= 0 {
			poll = s.defaults.PollInterval
		}
		req.Wait, req.PollInterval = 0, 0
		for {
			grant, err := s.Acquire(ctx, req)
			if err == nil {
				return grant, nil
			}
			e := reason.As(err)
			if e == nil || e.Reason != reason.ReasonAlreadyClaimed {
				return Grant{}, err
			}
			if s.clock.Monotonic() >= deadline {
				return Grant{}, reason.New(reason.ReasonWaitTimeout, "bounded acquire wait expired").With("holder", e.Details["holder"])
			}
			remaining := deadline - s.clock.Monotonic()
			delay := poll
			jitter := poll / 5
			if jitter > 0 {
				if int64(s.clock.Monotonic()/time.Nanosecond)%2 == 0 {
					delay += jitter
				} else {
					delay -= jitter
				}
			}
			if delay > remaining {
				delay = remaining
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				// Between attempts nothing is in flight, so no claim committed.
				return Grant{}, reason.New(reason.ReasonCancelled, "acquire wait cancelled")
			case <-timer.C:
			}
		}
	}
	if err := validateResources(req.Resources); err != nil {
		return Grant{}, err
	}
	if req.ClaimID == "" {
		return Grant{}, reason.Invalid("claim ID is required until handle-backed acquisition is available")
	}
	if req.RequestNotAfter.IsZero() {
		return Grant{}, reason.Invalid("requestNotAfter is required until handle-backed acquisition is available")
	}
	if err := validateToken(req.Token); err != nil {
		return Grant{}, err
	}
	ttl := req.TTL
	if ttl == 0 {
		ttl = s.defaults.TTL
	}
	if err := validateTTL(ttl); err != nil {
		return Grant{}, err
	}
	if req.Actor != nil && (req.Wait != 0 || req.PollInterval != 0 || req.LocalReplaceAllowed || !req.HoldUntil.IsZero() || req.LegacyRequestHash != "") {
		return Grant{}, reason.Invalid("remote acquire contains local-only fields")
	}
	now := s.clock.Now()
	deadline := req.RequestNotAfter
	if !deadline.After(now) || deadline.After(now.Add(24*time.Hour)) {
		return Grant{}, reason.New(reason.ReasonReplayExpired, "request replay deadline must be within 24 hours")
	}
	claimID := req.ClaimID
	if claimID == "" {
		claimID = s.ids.Generate()
	}
	if !validID(claimID) {
		return Grant{}, reason.Invalid("claim ID must be 32 lowercase hex characters")
	}
	agent, session := strings.TrimSpace(req.AgentID), strings.TrimSpace(req.SessionID)
	if agent == "" {
		return Grant{}, reason.New(reason.ReasonAgentIDRequired, "agent identity is required")
	}
	if session == "" {
		session = s.ids.Generate()
	}
	if err := validateIdentity("agent ID", agent); err != nil {
		return Grant{}, err
	}
	if err := validateIdentity("session ID", session); err != nil {
		return Grant{}, err
	}
	work := req.WorkKey
	if work == "" {
		work = strings.Join(req.Resources, ",")
	}
	if err := validatePublicText("work key", work); err != nil {
		return Grant{}, err
	}
	authority := req.AuthorityID
	if authority == "" {
		return Grant{}, reason.Invalid("authority ID is required for stateless acquisition")
	}
	if req.Actor == nil && authority != s.st.AuthorityID() {
		return Grant{}, reason.New(reason.ReasonAuthorityMismatch, "authority identity does not match")
	}
	intent := map[string]any{"kind": "acquire", "authorityId": authority, "claimId": claimID, "resources": req.Resources, "agentId": agent, "sessionId": session, "workKey": work, "ttl": ttl.Microseconds(), "requestNotAfter": deadline.UTC().UnixMicro(), "localReplaceAllowed": req.LocalReplaceAllowed, "coordinationOnly": req.CoordinationOnly}
	if req.Actor != nil {
		intent["protocolVersion"], intent["expectedRestoreId"], intent["installationId"], intent["maxHold"] = "worklease-http/1", req.Actor.ExpectedRestoreID, req.Actor.InstallationID, req.MaxHold.Microseconds()
	}
	var hash string
	if req.Actor == nil {
		hash = lifecycleRequestHash(intent, req.HoldUntil)
	}
	tokenHash := hashToken(req.Token)
	var result Grant
	err := s.st.WriteAt(ctx, now, func(tx *store.Tx) error {
		effective, err := s.effectiveRemoteNow(tx, req.Actor, "write", now)
		if err != nil {
			return err
		}
		if req.Actor != nil && req.AuthorityID != req.Actor.AuthorityID {
			return reason.New(reason.ReasonAuthorityMismatch, "authority identity does not match")
		}
		if req.Actor != nil {
			intent["installationId"] = req.Actor.InstallationID
			intent["protocolVersion"] = "worklease-http/1"
			hash = lifecycleRequestHash(intent, req.HoldUntil)
		}
		// Acquire is idempotent on claim ID. Authenticate a replay against the
		// retained epoch even when the current claim has already ended.
		var op operationRow
		found, err := readOperation(tx, claimID, claimID, &op)
		if err != nil {
			return err
		}
		if found {
			if subtle.ConstantTimeCompare([]byte(op.TokenHash), []byte(tokenHash)) != 1 {
				return reason.New(reason.ReasonInvalidToken, "credential is invalid")
			}
			if op.Remote && (req.Actor == nil || req.Actor.InstallationID != op.InstallationID) {
				return reason.New(reason.ReasonAuthorizationDenied, "operation belongs to another installation")
			}
			if !requestHashMatches(op.RequestHash, hash, req.LegacyRequestHash) {
				return reason.New(reason.ReasonOperationRequestMismatch, "request intent differs from the recorded operation")
			}
			if effective.UnixMicro() >= op.RequestNotAfter {
				return reason.New(reason.ReasonReplayExpired, "request replay deadline has passed")
			}
			result, err = grantFromClaimOrEpoch(tx, claimID, op.Receipt, true, s.st.AuthorityID(), effective.UnixMicro())
			if err == nil {
				result.Receipt.RequestHash = op.RequestHash
			}
			return err
		}
		unknown, required, err := unresolvedRecoveryClosure(tx, req.Resources)
		if err != nil {
			return err
		}
		inRecovery, _, err := recoveryMode(tx)
		if err != nil {
			return err
		}
		if req.Actor != nil && inRecovery && len(unknown) == 0 {
			return reason.New(reason.ReasonRecoveryRequired, "recovery acquire must cover unresolved predecessor work")
		}
		if len(required) > 32 {
			return reason.New(reason.ReasonRecoveryRequired, "recovery closure exceeds 32 resources").With("requiredResources", required).With("operations", unknown)
		}
		if !sameResourceMembers(req.Resources, required) {
			return reason.New(reason.ReasonOperationInProgress, "acquire must cover every resource of unresolved predecessor operations").With("requiredResources", required).With("operations", unknown)
		}
		if req.Actor != nil {
			if inRecovery {
				if err := s.remoteAdmissionLimits(ttl, req.MaxHold); err != nil {
					return err
				}
			} else if _, err := s.remoteAdmission(req.Resources, ttl, req.MaxHold); err != nil {
				return err
			}
		}
		result.UnknownOperations = append(result.UnknownOperations, unknown...)
		// Preflight the entire request before changing any projection. Preserve
		// caller order for contention and recovery while retiring each distinct
		// expired predecessor only once.
		expired := map[string]claimRow{}
		var expiredOrder []string
		for _, resource := range req.Resources {
			var old claimRow
			exists, err := readClaimForResource(tx, resource, &old)
			if err != nil {
				return err
			}
			if !exists {
				if recovery, found, e := latestRecovery(tx, resource); e != nil {
					return e
				} else if found {
					result.Recovery = append(result.Recovery, recovery)
				}
				continue
			}
			if old.ExpiresAt > effective.UnixMicro() {
				return reason.New(reason.ReasonAlreadyClaimed, "resource is already claimed").With("resource", resource).With("holder", map[string]any{"claimId": old.ClaimID, "resources": old.Resources, "sessionId": old.SessionID, "agentId": old.AgentID, "workKey": old.WorkKey, "expiresAt": formatMicros(old.ExpiresAt)})
			}
			if _, found := expired[old.ClaimID]; !found {
				expired[old.ClaimID] = old
				expiredOrder = append(expiredOrder, old.ClaimID)
			}
			if old.Checkpoint != "" {
				var checkpoint any
				if e := json.Unmarshal([]byte(old.Checkpoint), &checkpoint); e != nil {
					return storage(e)
				}
				result.Recovery = append(result.Recovery, Recovery{Resource: resource, ClaimID: old.ClaimID, CheckpointPresent: true, Checkpoint: checkpoint})
			} else {
				result.Recovery = append(result.Recovery, Recovery{Resource: resource, ClaimID: old.ClaimID})
			}
		}
		for _, oldID := range expiredOrder {
			if err := endClaim(tx, expired[oldID], effective.UnixMicro(), "expired", "expired-replaced", nil); err != nil {
				return err
			}
		}
		acquired := effective.UnixMicro()
		expires := acquired + ttl.Microseconds()
		admittedTTL, admittedHold := int64(0), int64(0)
		installation, restore, remote := "", "", 0
		if req.Actor != nil {
			admittedTTL = s.remote.MaxTTL.Microseconds()
			admittedHold = acquired + req.MaxHold.Microseconds()
			installation, restore, remote = req.Actor.InstallationID, s.st.RestoreID(), 1
			if expires > admittedHold {
				expires = admittedHold
			}
		} else if !req.HoldUntil.IsZero() && expires > req.HoldUntil.UnixMicro() {
			expires = req.HoldUntil.UnixMicro()
		}
		if expires <= acquired {
			return reason.New(reason.ReasonClaimExpired, "lease hold deadline has passed")
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO claims(claim_id,token_hash,revision,agent_id,session_id,work_key,guarantee,local_replace_allowed,acquired_at,ttl_us,heartbeat_at,expires_at,checkpoint,admitted_ttl_us,admitted_hold_until,installation_id,restore_id,remote) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,NULL,?,?,?,?,?)`, claimID, tokenHash, 1, agent, session, work, "local-coordination", boolInt(req.LocalReplaceAllowed && !req.CoordinationOnly), acquired, ttl.Microseconds(), acquired, expires, nullInt(admittedTTL), nullInt(admittedHold), nullString(installation), nullString(restore), remote); err != nil {
			return storage(err)
		}
		for i, resource := range req.Resources {
			if beforeClaimResourceInsert != nil {
				if err := beforeClaimResourceInsert(i, resource); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO claim_resources(resource,claim_id,position) VALUES(?,?,?)`, resource, claimID, i); err != nil {
				return storage(err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO epochs(claim_id,token_hash,agent_id,session_id,work_key,guarantee,local_replace_allowed,acquired_at,acquired_seq,checkpoint,admitted_ttl_us,admitted_hold_until,installation_id,restore_id,remote) VALUES(?,?,?,?,?,?,?,?,?,NULL,?,?,?,?,?)`, claimID, tokenHash, agent, session, work, "local-coordination", boolInt(req.LocalReplaceAllowed && !req.CoordinationOnly), acquired, 0, nullInt(admittedTTL), nullInt(admittedHold), nullString(installation), nullString(restore), remote); err != nil {
			return storage(err)
		}
		for i, resource := range req.Resources {
			if _, err := tx.ExecContext(ctx, `INSERT INTO epoch_resources(claim_id,resource,position) VALUES(?,?,?)`, claimID, resource, i); err != nil {
				return storage(err)
			}
		}
		rev := int64(1)
		event := store.Event{At: time.UnixMicro(acquired), Kind: "acquired", ClaimID: claimID, Resources: req.Resources, Revision: &rev, AgentID: agent}
		if req.Actor != nil {
			event.InstallationID, event.RestoreID, event.Remote = installation, restore, true
		}
		seq, err := tx.AppendEvent(event)
		if err != nil {
			return storage(err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE epochs SET acquired_seq=? WHERE claim_id=?`, seq, claimID); err != nil {
			return storage(err)
		}
		receipt := map[string]any{"claimId": claimID, "revision": int64(1), "resources": req.Resources, "expiresAt": formatMicros(expires)}
		if len(result.Recovery) > 0 {
			receipt["recovery"] = result.Recovery
		}
		if len(result.UnknownOperations) > 0 {
			receipt["unknownOperations"] = result.UnknownOperations
		}
		encoded, _ := json.Marshal(receipt)
		if _, err := tx.ExecContext(ctx, `INSERT INTO operations(claim_id,operation_id,kind,request_hash,request_not_after,expected_revision,state,receipt,started_at,started_seq,completed_at,completed_seq,installation_id,restore_id,remote) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, claimID, claimID, "acquire", hash, deadline.UnixMicro(), 1, "completed", string(encoded), acquired, seq, acquired, seq, nullString(installation), nullString(restore), remote); err != nil {
			return storage(err)
		}
		result.ClaimID = claimID
		result.Resources = append([]string(nil), req.Resources...)
		result = Grant{ClaimID: claimID, Resources: append([]string(nil), req.Resources...), UnknownOperations: append([]string(nil), result.UnknownOperations...), Recovery: append([]Recovery(nil), result.Recovery...), AgentID: agent, SessionID: session, WorkKey: work, Revision: 1, AcquiredAt: time.UnixMicro(acquired).UTC(), ExpiresAt: time.UnixMicro(expires).UTC(), Guarantee: "local-coordination", AuthorityID: authority, LocalReplaceAllowed: req.LocalReplaceAllowed && !req.CoordinationOnly, Active: true, InstallationID: installation, RestoreID: restore, Receipt: Receipt{OperationID: claimID, ClaimID: claimID, Kind: "acquire", RequestHash: hash, Revision: 1, Committed: true, Result: receipt}}
		return nil
	})
	if err != nil {
		return Grant{}, err
	}
	return result, nil
}

func (s *Service) Status(ctx context.Context, sel Selector) (Status, error) {
	if sel.Actor == nil && sel.AuthorityID != "" && sel.AuthorityID != s.st.AuthorityID() {
		return Status{}, reason.New(reason.ReasonAuthorityMismatch, "authority identity does not match")
	}
	var out Status
	err := s.st.Read(ctx, func(tx *store.Tx) error {
		if err := s.authorizeRemote(tx, sel.Actor, "read"); err != nil {
			return err
		}
		if sel.Actor != nil && sel.AuthorityID != sel.Actor.AuthorityID {
			return reason.New(reason.ReasonAuthorityMismatch, "authority identity does not match")
		}
		if sel.ClaimID != "" {
			var row claimRow
			ok, err := readClaim(tx, sel.ClaimID, &row)
			if err != nil {
				return err
			}
			if ok {
				v, err := row.view(s.st.AuthorityID(), s.clock.Now().UnixMicro())
				if err != nil {
					return err
				}
				unknown, err := unresolvedForResources(tx, row.Resources)
				if err != nil {
					return err
				}
				v.UnknownOperations = unknown
				out.Claim = &v
			}
			return nil
		}
		resources := sel.Resources
		if sel.Resource != "" {
			resources = []string{sel.Resource}
		}
		if len(resources) == 0 {
			return nil
		}
		seen := map[string]bool{}
		for _, resource := range resources {
			var row claimRow
			ok, err := readClaimForResource(tx, resource, &row)
			if err != nil {
				return err
			}
			if !ok {
				out.Resources = append(out.Resources, ResourceStatus{Resource: resource, State: "free"})
				continue
			}
			v, e := row.view(s.st.AuthorityID(), s.clock.Now().UnixMicro())
			if e != nil {
				return e
			}
			unknown, e := unresolvedForResources(tx, row.Resources)
			if e != nil {
				return e
			}
			v.UnknownOperations = unknown
			state := "expired"
			if v.Active {
				state = "active"
			}
			out.Resources = append(out.Resources, ResourceStatus{Resource: resource, State: state, Claim: &v})
			if !seen[row.ClaimID] {
				out.Claims = append(out.Claims, v)
				seen[row.ClaimID] = true
			}
		}
		return nil
	})
	return out, err
}
func (s *Service) List(ctx context.Context, filter string, actors ...*RemoteActor) ([]ClaimView, error) {
	var actor *RemoteActor
	if len(actors) > 0 {
		actor = actors[0]
	}
	var out []ClaimView
	err := s.st.Read(ctx, func(tx *store.Tx) error {
		if err := s.authorizeRemote(tx, actor, "read"); err != nil {
			return err
		}
		q := `SELECT DISTINCT c.claim_id,c.token_hash,c.revision,c.agent_id,c.session_id,c.work_key,c.guarantee,c.local_replace_allowed,c.acquired_at,c.ttl_us,c.heartbeat_at,c.expires_at,coalesce(c.checkpoint,''),coalesce(c.admitted_ttl_us,0),coalesce(c.admitted_hold_until,0),coalesce(c.installation_id,''),coalesce(c.restore_id,''),c.remote FROM claims c JOIN claim_resources cr ON cr.claim_id=c.claim_id`
		var args []any
		if filter != "" {
			q += ` WHERE cr.resource=?`
			args = append(args, filter)
		}
		q += ` ORDER BY c.acquired_at,c.claim_id`
		rows, e := tx.QueryContext(ctx, q, args...)
		if e != nil {
			return storage(e)
		}
		defer rows.Close()
		for rows.Next() {
			var r claimRow
			if e := rows.Scan(r.scanArgs()...); e != nil {
				return storage(e)
			}
			if e := loadResources(tx, &r); e != nil {
				return e
			}
			v, e := r.view(s.st.AuthorityID(), s.clock.Now().UnixMicro())
			if e != nil {
				return e
			}
			v.UnknownOperations, e = unresolvedForResources(tx, r.Resources)
			if e != nil {
				return e
			}
			out = append(out, v)
		}
		return rows.Err()
	})
	return out, err
}

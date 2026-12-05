// Package gc implements transactional retention for the local authority.
package gc

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/brettinternet/worklease/internal/reason"
	"github.com/brettinternet/worklease/internal/store"
)

const DefaultRetentionDays = 30.0

// Request describes one retention run. Cutoff is strict: records exactly at
// the cutoff are retained. Now is supplied by callers that own an authority
// clock; a zero value uses the process wall clock.
type Request struct {
	Cutoff        time.Time
	RetentionDays float64
	Apply         bool
	Now           time.Time
}

type Summary struct {
	Count  int        `json:"count"`
	Oldest *time.Time `json:"oldest,omitempty"`
	Newest *time.Time `json:"newest,omitempty"`
}

type Result struct {
	DryRun            bool               `json:"dryRun"`
	CapturedAt        time.Time          `json:"capturedAt"`
	Cutoff            time.Time          `json:"cutoff"`
	RetentionDays     *float64           `json:"retentionDays,omitempty"`
	Eligible          map[string]Summary `json:"eligible"`
	Protected         map[string]Summary `json:"protected"`
	Retired           map[string]Summary `json:"retired,omitempty"`
	Collected         map[string]Summary `json:"collected,omitempty"`
	PrunedThrough     string             `json:"prunedThroughSequence"`
	LastEventSequence string             `json:"lastEventSequence"`
}

type Service struct {
	st *store.Store
	tx *store.Tx
}

func New(st *store.Store) *Service { return &Service{st: st} }

// NewTransaction runs retention inside a caller-owned serialized transaction.
func NewTransaction(tx *store.Tx) *Service { return &Service{tx: tx} }

// Collect previews or applies retention in one authority transaction.
func (s *Service) Collect(ctx context.Context, req Request) (Result, error) {
	if s == nil || (s.st == nil && s.tx == nil) {
		return Result{}, reason.New(reason.ReasonStorageFailure, "authority is not available")
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	cutoff, days, err := resolveCutoff(now, req.Cutoff, req.RetentionDays)
	if err != nil {
		return Result{}, err
	}
	result := Result{DryRun: !req.Apply, CapturedAt: now, Cutoff: cutoff.UTC(), Eligible: map[string]Summary{}, Protected: map[string]Summary{}, PrunedThrough: "0", LastEventSequence: "0"}
	if days != nil {
		result.RetentionDays = days
	}
	work := func(tx *store.Tx) error {
		authorityNow := now.UnixMicro()
		if req.Apply {
			var clockErr error
			authorityNow, clockErr = checkedNow(tx, authorityNow)
			if clockErr != nil {
				return clockErr
			}
		}
		inventory, err := inspect(tx, cutoff.UnixMicro(), authorityNow)
		if err != nil {
			return err
		}
		result.Eligible, result.Protected = inventory.eligible, inventory.protected
		result.PrunedThrough, result.LastEventSequence = inventory.pruned, inventory.last
		if !req.Apply {
			result.Eligible["events"] = inventory.eventSummary
			return nil
		}
		retired := map[string]Summary{}
		for _, claim := range inventory.retire {
			retirementAt := time.UnixMicro(authorityNow).UTC()
			seq, e := tx.AppendEvent(store.Event{At: retirementAt, Kind: "expired-retired", ClaimID: claim.id, Resources: claim.resources, AgentID: claim.agent, Detail: map[string]any{"reason": "expired"}})
			if e != nil {
				return storage(e)
			}
			if _, e = tx.ExecContext(ctx, `UPDATE epochs SET ended_at=?,ended_seq=?,ended_recorded_at=?,end_reason='expired',final_revision=?,checkpoint=? WHERE claim_id=? AND ended_at IS NULL`, claim.expires, seq, authorityNow, claim.revision, nullable(claim.checkpoint), claim.id); e != nil {
				return storage(e)
			}
			if _, e = tx.ExecContext(ctx, `DELETE FROM claims WHERE claim_id=?`, claim.id); e != nil {
				return storage(e)
			}
			addSummary(retired, "expiredClaims", claim.expires)
		}
		result.Retired = retired
		// Recompute after retirement. The just-retired epochs have a fresh
		// ended_recorded_at and therefore cannot be removed in this run.
		post, e := inspect(tx, cutoff.UnixMicro(), authorityNow)
		if e != nil {
			return e
		}
		result.Eligible, result.Protected = post.eligible, post.protected
		for _, epoch := range post.deleteEpochs {
			if _, e = tx.ExecContext(ctx, `DELETE FROM reconciliations WHERE claim_id=?`, epoch.id); e != nil {
				return storage(e)
			}
			if _, e = tx.ExecContext(ctx, `DELETE FROM operations WHERE claim_id=?`, epoch.id); e != nil {
				return storage(e)
			}
			if _, e = tx.ExecContext(ctx, `DELETE FROM epochs WHERE claim_id=?`, epoch.id); e != nil {
				return storage(e)
			}
		}
		collected := map[string]Summary{}
		for _, epoch := range post.deleteEpochs {
			addSummary(collected, "epochs", epoch.recorded)
		}
		if len(post.deleteEvents) > 0 {
			lastRemoved := post.deleteEvents[len(post.deleteEvents)-1].seq
			if _, e = tx.ExecContext(ctx, `DELETE FROM events WHERE seq <= ?`, lastRemoved); e != nil {
				return storage(e)
			}
			for _, ev := range post.deleteEvents {
				addSummary(collected, "events", ev.at)
			}
			if _, e = tx.ExecContext(ctx, `UPDATE meta SET value=? WHERE key='pruned_through_seq' AND CAST(value AS INTEGER) < ?`, strconv.FormatInt(lastRemoved, 10), lastRemoved); e != nil {
				return storage(e)
			}
			result.PrunedThrough = strconv.FormatInt(lastRemoved, 10)
		}
		// Delete invite_redemptions before invites to respect ON DELETE RESTRICT.
		if len(post.deleteInviteRedemptions) > 0 {
			if _, e = tx.ExecContext(ctx, `DELETE FROM invite_redemptions WHERE replay_until < ?`, cutoff.UnixMicro()); e != nil {
				return storage(e)
			}
			for _, at := range post.deleteInviteRedemptions {
				addSummary(collected, "inviteRedemptions", at)
			}
		}
		if len(post.deleteAdminReplays) > 0 {
			if _, e = tx.ExecContext(ctx, `DELETE FROM admin_operation_replays WHERE request_not_after < ?`, cutoff.UnixMicro()); e != nil {
				return storage(e)
			}
			for _, at := range post.deleteAdminReplays {
				addSummary(collected, "adminOperationReplays", at)
			}
		}
		if len(post.deleteInvites) > 0 {
			if _, e = tx.ExecContext(ctx, `DELETE FROM invites
				WHERE request_not_after <= ?
				  AND ((state = 'used' AND used_at < ?) OR (state = 'revoked' AND revoked_at < ?) OR (state = 'active' AND expires_at < ?))
				  AND NOT EXISTS (SELECT 1 FROM invite_redemptions r WHERE r.invite_id = invites.invite_id)`,
				authorityNow, cutoff.UnixMicro(), cutoff.UnixMicro(), cutoff.UnixMicro()); e != nil {
				return storage(e)
			}
			for _, at := range post.deleteInvites {
				addSummary(collected, "invites", at)
			}
		}
		// This marker is deliberately appended after all deletions. It is never
		// eligible in the same run and makes the write visible in the feed.
		totalDeleted := len(post.deleteEpochs) + len(post.deleteEvents) + len(post.deleteInviteRedemptions) + len(post.deleteAdminReplays) + len(post.deleteInvites)
		if _, e = tx.AppendEvent(store.Event{At: time.UnixMicro(authorityNow).UTC(), Kind: "gc-applied", Detail: map[string]any{"count": totalDeleted}}); e != nil {
			return storage(e)
		}
		last, pruned, e := readWatermarks(tx)
		if e != nil {
			return e
		}
		result.LastEventSequence, result.PrunedThrough = strconv.FormatInt(last, 10), strconv.FormatInt(pruned, 10)
		result.Collected = collected
		return nil
	}
	if s.tx != nil {
		err = work(s.tx)
	} else if req.Apply {
		err = s.st.WriteAt(ctx, now, work)
	} else {
		err = s.st.Read(ctx, work)
	}
	if err != nil {
		return Result{}, err
	}
	return result, nil
}

func resolveCutoff(now, cutoff time.Time, days float64) (time.Time, *float64, error) {
	if !cutoff.IsZero() && days != 0 {
		return time.Time{}, nil, reason.Invalid("retention-days and cutoff are mutually exclusive")
	}
	if !cutoff.IsZero() {
		cutoff = cutoff.UTC()
		if cutoff.After(now) {
			return time.Time{}, nil, reason.Invalid("gc cutoff cannot be in the future")
		}
		return cutoff, nil, nil
	}
	if days == 0 {
		days = DefaultRetentionDays
	}
	if math.IsNaN(days) || math.IsInf(days, 0) || days <= 0 || days > 36500 {
		return time.Time{}, nil, reason.Invalid("retention-days must be greater than 0 and at most 36500")
	}
	return now.Add(-time.Duration(days * 24 * float64(time.Hour))), &days, nil
}

type claim struct {
	id, agent         string
	resources         []string
	expires, revision int64
	checkpoint        string
}
type epoch struct {
	id                 string
	acquired, recorded int64
}
type event struct{ seq, at int64 }
type inventory struct {
	eligible, protected     map[string]Summary
	retire                  []claim
	deleteEpochs            []epoch
	deleteEvents            []event
	deleteInvites           []int64
	deleteInviteRedemptions []int64
	deleteAdminReplays      []int64
	eventSummary            Summary
	pruned, last            string
}

func inspect(tx *store.Tx, cutoff, now int64) (inventory, error) {
	ctx := context.Background()
	out := inventory{eligible: map[string]Summary{}, protected: map[string]Summary{}}
	rows, err := tx.QueryContext(ctx, `SELECT c.claim_id,c.agent_id,c.expires_at,c.revision,coalesce(c.checkpoint,''),
		EXISTS(SELECT 1 FROM operations o WHERE o.claim_id=c.claim_id AND o.state='started')
		FROM claims c WHERE c.expires_at < ? ORDER BY c.expires_at,c.claim_id`, cutoff)
	if err != nil {
		return out, storage(err)
	}
	for rows.Next() {
		var c claim
		var protected int
		if err := rows.Scan(&c.id, &c.agent, &c.expires, &c.revision, &c.checkpoint, &protected); err != nil {
			rows.Close()
			return out, storage(err)
		}
		if protected != 0 {
			addSummary(out.protected, "expiredClaims", c.expires)
		} else {
			addSummary(out.eligible, "expiredClaims", c.expires)
			out.retire = append(out.retire, c)
		}
	}
	if err := rows.Close(); err != nil {
		return out, storage(err)
	}
	if len(out.retire) > 0 {
		resRows, err := tx.QueryContext(ctx, `SELECT er.claim_id,er.resource
			FROM epoch_resources er
			JOIN claims c ON c.claim_id=er.claim_id
			WHERE c.expires_at < ?
			ORDER BY er.claim_id,er.position`, cutoff)
		if err != nil {
			return out, storage(err)
		}
		byClaim := make(map[string][]string, len(out.retire))
		for resRows.Next() {
			var cid, res string
			if err := resRows.Scan(&cid, &res); err != nil {
				resRows.Close()
				return out, storage(err)
			}
			byClaim[cid] = append(byClaim[cid], res)
		}
		if err := resRows.Close(); err != nil {
			return out, storage(err)
		}
		for i := range out.retire {
			out.retire[i].resources = byClaim[out.retire[i].id]
		}
	}

	// Epochs are considered as a single ordered stream. Once an epoch is
	// retained, newer epochs cannot be deleted, preserving a truthful prefix.
	epochRows, err := tx.QueryContext(ctx, `WITH op_agg AS (
		SELECT claim_id,
		       MAX(CASE WHEN state = 'started' THEN 1 ELSE 0 END) AS has_started,
		       MAX(request_not_after) AS max_not_after
		FROM operations
		GROUP BY claim_id
	),
	rec_agg AS (
		SELECT claim_id, MAX(recorded_at) AS max_recorded_at
		FROM reconciliations
		GROUP BY claim_id
	)
	SELECT e.claim_id, e.acquired_seq, e.ended_at, e.ended_recorded_at,
	       c.expires_at, COALESCE(o.has_started, 0), o.max_not_after, r.max_recorded_at
	FROM epochs e
	LEFT JOIN claims c ON c.claim_id = e.claim_id
	LEFT JOIN op_agg o ON o.claim_id = e.claim_id
	LEFT JOIN rec_agg r ON r.claim_id = e.claim_id
	ORDER BY e.acquired_seq, e.claim_id`)
	if err != nil {
		return out, storage(err)
	}
	prefix := true
	var retainedSeq int64
	for epochRows.Next() {
		var e epoch
		var endedAt, recorded, claimExpires, maxOpNotAfter, maxRecAt sql.NullInt64
		var hasStarted int
		if err := epochRows.Scan(&e.id, &e.acquired, &endedAt, &recorded, &claimExpires, &hasStarted, &maxOpNotAfter, &maxRecAt); err != nil {
			epochRows.Close()
			return out, storage(err)
		}
		if recorded.Valid {
			e.recorded = recorded.Int64
		} else {
			e.recorded = now
		}
		eligible := endedAt.Valid && recorded.Valid && recorded.Int64 < cutoff &&
			hasStarted == 0 &&
			!(maxOpNotAfter.Valid && maxOpNotAfter.Int64 > now) &&
			!(maxRecAt.Valid && maxRecAt.Int64 >= cutoff)
		if prefix && eligible {
			recordedAt := maxInt64(recorded.Int64, maxInt64(maxOpNotAfter.Int64, maxRecAt.Int64))
			out.deleteEpochs = append(out.deleteEpochs, e)
			addSummary(out.eligible, "epochs", recordedAt)
		} else {
			prefix = false
			if claimExpires.Valid && claimExpires.Int64 > now {
				addSummary(out.protected, "activeClaims", now)
			}
			if retainedSeq == 0 || e.acquired < retainedSeq {
				retainedSeq = e.acquired
			}
			addSummary(out.protected, "epochs", e.recorded)
		}
	}
	if err := epochRows.Close(); err != nil {
		return out, storage(err)
	}

	// Event deletion is also a prefix. The first retained epoch pins all
	// events at and after its acquisition sequence.
	boundary := retainedSeq
	if boundary == 0 {
		boundary = math.MaxInt64
	}
	eventRows, err := tx.QueryContext(ctx, `SELECT seq,at FROM events ORDER BY seq`)
	if err != nil {
		return out, storage(err)
	}
	for eventRows.Next() {
		var e event
		if err := eventRows.Scan(&e.seq, &e.at); err != nil {
			eventRows.Close()
			return out, storage(err)
		}
		if e.seq >= boundary || e.at >= cutoff {
			break
		}
		out.deleteEvents = append(out.deleteEvents, e)
	}
	if err := eventRows.Close(); err != nil {
		return out, storage(err)
	}
	for _, e := range out.deleteEvents {
		addSummary(out.eligible, "events", e.at)
	}
	out.eventSummary = out.eligible["events"]

	if err := inspectInvitesAndReplays(ctx, tx, cutoff, now, &out); err != nil {
		return out, err
	}

	last, pruned, err := readWatermarks(tx)
	if err != nil {
		return out, err
	}
	out.last, out.pruned = strconv.FormatInt(last, 10), strconv.FormatInt(pruned, 10)
	return out, nil
}

func inspectInvitesAndReplays(ctx context.Context, tx *store.Tx, cutoff, now int64, out *inventory) error {
	redemptionRows, err := tx.QueryContext(ctx, `SELECT replay_until FROM invite_redemptions`)
	if err != nil {
		return storage(err)
	}
	for redemptionRows.Next() {
		var replayUntil int64
		if err := redemptionRows.Scan(&replayUntil); err != nil {
			redemptionRows.Close()
			return storage(err)
		}
		if replayUntil < cutoff {
			addSummary(out.eligible, "inviteRedemptions", replayUntil)
			out.deleteInviteRedemptions = append(out.deleteInviteRedemptions, replayUntil)
		} else {
			addSummary(out.protected, "inviteRedemptions", replayUntil)
		}
	}
	if err := redemptionRows.Close(); err != nil {
		return storage(err)
	}

	hasAdminReplays, err := tableExists(ctx, tx, "admin_operation_replays")
	if err != nil {
		return storage(err)
	}
	if hasAdminReplays {
		replayRows, err := tx.QueryContext(ctx, `SELECT request_not_after FROM admin_operation_replays`)
		if err != nil {
			return storage(err)
		}
		for replayRows.Next() {
			var notAfter int64
			if err := replayRows.Scan(&notAfter); err != nil {
				replayRows.Close()
				return storage(err)
			}
			if notAfter < cutoff {
				addSummary(out.eligible, "adminOperationReplays", notAfter)
				out.deleteAdminReplays = append(out.deleteAdminReplays, notAfter)
			} else {
				addSummary(out.protected, "adminOperationReplays", notAfter)
			}
		}
		if err := replayRows.Close(); err != nil {
			return storage(err)
		}
	}

	inviteRows, err := tx.QueryContext(ctx, `SELECT i.state, i.expires_at, i.used_at, i.revoked_at, i.request_not_after, r.replay_until
		FROM invites i
		LEFT JOIN invite_redemptions r ON r.invite_id = i.invite_id`)
	if err != nil {
		return storage(err)
	}
	for inviteRows.Next() {
		var state string
		var expiresAt, requestNotAfter int64
		var usedAt, revokedAt, redemptionReplayUntil sql.NullInt64
		if err := inviteRows.Scan(&state, &expiresAt, &usedAt, &revokedAt, &requestNotAfter, &redemptionReplayUntil); err != nil {
			inviteRows.Close()
			return storage(err)
		}
		var terminalAt int64
		switch state {
		case "used":
			terminalAt = usedAt.Int64
		case "revoked":
			terminalAt = revokedAt.Int64
		default:
			terminalAt = expiresAt
		}
		redemptionSurvives := redemptionReplayUntil.Valid && redemptionReplayUntil.Int64 >= cutoff
		if terminalAt < cutoff && requestNotAfter <= now && !redemptionSurvives {
			addSummary(out.eligible, "invites", terminalAt)
			out.deleteInvites = append(out.deleteInvites, terminalAt)
		} else {
			addSummary(out.protected, "invites", terminalAt)
		}
	}
	return storage(inviteRows.Close())
}

func tableExists(ctx context.Context, tx *store.Tx, name string) (bool, error) {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

func addSummary(m map[string]Summary, key string, micros int64) {
	v := m[key]
	v.Count++
	t := time.UnixMicro(micros).UTC()
	if v.Oldest == nil || t.Before(*v.Oldest) {
		v.Oldest = &t
	}
	if v.Newest == nil || t.After(*v.Newest) {
		v.Newest = &t
	}
	m[key] = v
}
func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
func nullable(value string) any {
	if value == "" {
		return nil
	}
	return value
}
func readWatermarks(tx *store.Tx) (int64, int64, error) {
	var lastRaw, prunedRaw string
	if err := tx.QueryRowContext(context.Background(), `SELECT value FROM meta WHERE key='last_event_seq'`).Scan(&lastRaw); err != nil {
		return 0, 0, storage(err)
	}
	if err := tx.QueryRowContext(context.Background(), `SELECT value FROM meta WHERE key='pruned_through_seq'`).Scan(&prunedRaw); err != nil {
		return 0, 0, storage(err)
	}
	last, err := strconv.ParseInt(lastRaw, 10, 64)
	if err != nil || last < 0 {
		return 0, 0, reason.New(reason.ReasonSchemaCorrupt, "event watermark is invalid")
	}
	pruned, err := strconv.ParseInt(prunedRaw, 10, 64)
	if err != nil || pruned < 0 {
		return 0, 0, reason.New(reason.ReasonSchemaCorrupt, "pruned event watermark is invalid")
	}
	return last, pruned, nil
}
func checkedNow(tx *store.Tx, now int64) (int64, error) {
	var raw string
	if err := tx.QueryRowContext(context.Background(), `SELECT value FROM meta WHERE key='last_observed_at'`).Scan(&raw); err != nil {
		return 0, storage(err)
	}
	last, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, reason.New(reason.ReasonSchemaCorrupt, "authority clock watermark is invalid")
	}
	if now < last-1_000_000 {
		return 0, reason.New(reason.ReasonClockRegression, "authority clock moved backwards")
	}
	if now < last {
		return last, nil
	}
	return now, nil
}
func storage(err error) error {
	if err == nil {
		return nil
	}
	return reason.New(reason.ReasonStorageFailure, "garbage collection storage operation failed").With("cause", fmt.Sprint(err))
}

package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/tokayops/tokayops/internal/outbound"
	"github.com/tokayops/tokayops/internal/outbound/keys"
)

// The worker's side of delivery: what is overdue, what was abandoned, what can
// be claimed, and how one attempt is opened and closed.
//
// The cycle is three transactions rather than one, and that is not a style
// choice. now() is frozen at the start of a transaction, so a long recovery
// pass inside the same transaction as a claim would hand out leases that were
// already half spent by the time anyone looked at them.

// ExpireDueIntents ends the commitments whose deadline passed with nothing
// sent.
//
// A leased row is taken too. The lease is data, not a lock: its holder finds
// out at its next compare-and-set, which is the same way it finds out about
// every other decision made while it was away.
func (s *Store) ExpireDueIntents(ctx context.Context, family string, limit int) ([]outbound.Expired, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `
		UPDATE outbound_intents
		SET status = 'expired', lease_token = NULL, locked_until = NULL,
		    worker_id = NULL, capacity_wait_since = NULL, updated_at = now()
		WHERE id IN (
			SELECT id FROM outbound_intents
			WHERE delivery_family = $1 AND status = 'pending' AND expires_at <= now()
			ORDER BY expires_at, id
			LIMIT $2
			FOR UPDATE SKIP LOCKED
		)
		RETURNING id, COALESCE(alert_group_id, '')`, family, limit)
	if err != nil {
		return nil, fmt.Errorf("expire what is due: %w", err)
	}

	var expired []outbound.Expired
	for rows.Next() {
		var e outbound.Expired
		if err := rows.Scan(&e.IntentID, &e.AlertGroupID); err != nil {
			rows.Close()
			return nil, err
		}
		expired = append(expired, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for _, e := range expired {
		// A commitment that ended without a single attempt leaves nothing in
		// the journal but a changed status, which is not an explanation.
		if err := appendIntentEventTx(ctx, tx, e.IntentID, nextEventSeq, "expired",
			"the deadline passed before anything was sent", outbound.ActorWorker); err != nil {
			return nil, err
		}
		// Set-based, so the machine cannot be asked per row - but the alert
		// still hears exactly what T20 says it hears.
		if e.AlertGroupID != "" {
			message, eventType, ok := timelineLine(outbound.TimelineExpired, "")
			if !ok {
				return nil, outboundContractf("an expiry has no wording for the alert")
			}
			if err := addTimelineTx(ctx, tx, e.AlertGroupID, eventType, message,
				"system"); err != nil {
				return nil, err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for range expired {
		countTerminal(family, outbound.StatusExpired)
	}
	return expired, nil
}

// DueSnapshot answers two different questions in one pass over the queue.
//
// The scheduler needs the demand it can actually take: work whose deadline is
// alive and whose lease is free. The health signal needs the lateness of ALL
// due work, leased or not - a row claimed by an instance that then hung is
// exactly the failure a queue metric must not hide. Answering both from one
// number would either idle the pool or hide the outage.
func (s *Store) DueSnapshot(ctx context.Context, family string) ([]outbound.ProviderDue, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT due.provider,
		       count(*) FILTER (
		           WHERE (due.expires_at IS NULL OR due.expires_at > now())
		             AND (due.locked_until IS NULL OR due.locked_until <= now())) AS claimable_due,
		       count(*) FILTER (
		           WHERE (due.expires_at IS NULL OR due.expires_at > now())
		             AND (due.locked_until IS NULL OR due.locked_until <= now())
		             AND due.attempts_in_generation = 0) AS claimable_fresh,
		       EXTRACT(EPOCH FROM (now() - min(due.next_attempt_at))) AS lateness_seconds
		FROM outbound_intents due
		`+satelliteJoins+dmJoins+callSlotJoins+`
		WHERE due.delivery_family = $1 AND due.status = 'pending' AND due.next_attempt_at <= now()
		  `+satelliteMayGo+dmMayGo+callSlotMayGo+`
		GROUP BY due.provider`, family)
	if err != nil {
		return nil, fmt.Errorf("read the queue: %w", err)
	}
	defer rows.Close()

	var out []outbound.ProviderDue
	for rows.Next() {
		var due outbound.ProviderDue
		if err := rows.Scan(&due.Provider, &due.ClaimableDue, &due.ClaimableFresh,
			&due.LatenessSeconds); err != nil {
			return nil, err
		}
		out = append(out, due)
	}
	return out, rows.Err()
}

// ClaimDueIntents takes work for one provider, under a fresh lease each time.
//
// Every claim mints a NEW token. That is the fencing: a worker that comes back
// from the dead still holds the old one, and every mutation it attempts is
// compared against the token the row carries now.
func (s *Store) ClaimDueIntents(ctx context.Context,
	req outbound.ClaimRequest) ([]outbound.Leased, error) {

	if req.Limit <= 0 {
		return nil, nil
	}

	statement, err := claimStatement(req.Phase)
	if err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx, statement,
		req.Family, req.Provider, req.Limit, req.Lease.Seconds(),
		nilIfEmpty(req.WorkerID))
	if err != nil {
		return nil, fmt.Errorf("claim due work: %w", err)
	}
	defer rows.Close()

	type claimed struct {
		id    string
		token string
		until time.Time
	}
	var taken []claimed
	for rows.Next() {
		var c claimed
		if err := rows.Scan(&c.id, &c.token, &c.until); err != nil {
			return nil, err
		}
		taken = append(taken, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]outbound.Leased, 0, len(taken))
	for _, c := range taken {
		intent, err := s.GetIntent(ctx, c.id)
		if err != nil {
			return nil, err
		}
		if intent == nil {
			continue
		}
		out = append(out, outbound.Leased{
			Intent: *intent, LeaseToken: c.token, LockedUntil: c.until,
		})
	}
	return out, nil
}

// claimStatement is the claim for one phase.
//
// Two statements rather than one with a flag, because the flag is what stops
// the planner: a predicate hidden behind a parameter cannot be matched to an
// index, so the one statement that served both phases had to read and sort the
// whole due set of a provider to answer either of them. Spelled separately,
// each phase is a plain index scan.
//
// The phases are a closed set and an unrecognised one is refused rather than
// quietly treated as the broader of the two: handing out leases for work the
// caller did not ask for is not a default anybody would choose on purpose.
func claimStatement(phase outbound.ClaimPhase) (string, error) {
	shape := `
		UPDATE outbound_intents i
		SET lease_token = gen_random_uuid()::text,
		    locked_until = statement_timestamp() + make_interval(secs => $4),
		    worker_id = $5,
		    updated_at = now()
		FROM (
			SELECT due.id FROM outbound_intents due
			` + satelliteJoins + dmJoins + callSlotJoins + `
			WHERE due.delivery_family = $1 AND due.provider = $2 AND due.status = 'pending'
			  AND due.next_attempt_at <= now()
			  AND (due.expires_at IS NULL OR due.expires_at > now())
			  AND (due.locked_until IS NULL OR due.locked_until <= now())
			  ` + satelliteMayGo + dmMayGo + callSlotMayGo + `
			  %s
			ORDER BY %s
			LIMIT $3
			FOR UPDATE OF due SKIP LOCKED
		) taken
		WHERE i.id = taken.id
		RETURNING i.id, i.lease_token, i.locked_until`

	switch phase {
	case outbound.ClaimFirstAttempts:
		return fmt.Sprintf(shape,
			"AND due.attempts_in_generation = 0", "due.next_attempt_at, due.id"), nil

	case outbound.ClaimRetriesFirst:
		// FALSE sorts first, so a commitment that has already been attempted
		// comes before one that has not - which is what makes the share the
		// scheduler reserves for retries actually reach them. Without it, a
		// backlog of untried work that is older than the retries takes that
		// share too, and the oldest retry never goes out at all.
		return fmt.Sprintf(shape,
			"", "(due.attempts_in_generation = 0), due.next_attempt_at, due.id"), nil

	default:
		return "", outboundContractf("claim phase %q is not one this build takes", phase)
	}
}

// RecoverStaleAttempts closes the attempts whose worker never came back.
//
// One short unit of work per candidate, never one transaction for the batch: a
// batch would hold the alert groups of every commitment in it, and the
// acknowledgement of an unrelated alert would wait behind a recovery it has
// nothing to do with.
func (s *Store) RecoverStaleAttempts(ctx context.Context, family string, limit int) ([]outbound.Recovered, error) {
	type candidate struct {
		intentID   string
		attemptID  string
		groupID    string
		policy     outbound.AmbiguityPolicy
		completion outbound.CompletionMode
	}

	// An unlocked read: the guards are re-checked under the lock below, so a
	// candidate that stops qualifying between the two is skipped rather than
	// mishandled.
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, current_attempt_id, COALESCE(alert_group_id, ''), ambiguity_policy, completion_mode
		FROM outbound_intents
		WHERE delivery_family = $1 AND status = 'sending' AND locked_until <= now()
		ORDER BY locked_until, id
		LIMIT $2`, family, limit)
	if err != nil {
		return nil, fmt.Errorf("look for abandoned attempts: %w", err)
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.intentID, &c.attemptID, &c.groupID, &c.policy, &c.completion); err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var recovered []outbound.Recovered
	for _, c := range candidates {
		// The group is locked first for anything that could end up writing to
		// it - here, a policy that turns doubt into a success.
		// So is a call whose acceptance only means "queued": an event about
		// one of its calls may already have said how it ended, and the
		// verdict asked below writes to the group.
		lockGroup := c.groupID != "" && (c.policy == outbound.PolicyAssumeAccepted ||
			c.completion == outbound.CompletionOnProviderReceipt)

		result, err := s.recoverOne(ctx, c.intentID, c.attemptID, c.groupID, lockGroup)
		if err != nil {
			return recovered, err
		}
		if result != nil {
			recovered = append(recovered, *result)
		}
	}
	return recovered, nil
}

func (s *Store) recoverOne(ctx context.Context, intentID, attemptID, groupID string,
	lockGroup bool) (*outbound.Recovered, error) {

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	if err := setLockTimeoutTx(ctx, tx, s.lockTimeout); err != nil {
		return nil, err
	}
	if lockGroup {
		if err := lockAlertGroupTx(ctx, tx, groupID); err != nil {
			return nil, err
		}
	}

	intent, expired, err := lockIntentTx(ctx, tx, intentID)
	if err != nil {
		return nil, err
	}
	if intent == nil {
		return nil, nil
	}

	// Re-checked under the lock: the worker may have come back and finished it,
	// or another recovery may have got here first. Either way this one has
	// nothing left to do.
	var currentAttempt sql.NullString
	var stale bool
	if err := tx.QueryRowContext(ctx, `
		SELECT current_attempt_id, COALESCE(locked_until <= now(), FALSE)
		FROM outbound_intents WHERE id = $1`, intentID).Scan(&currentAttempt, &stale); err != nil {
		return nil, err
	}
	if intent.Status != outbound.StatusSending || !stale ||
		!currentAttempt.Valid || currentAttempt.String != attemptID {
		return nil, nil
	}

	// The history of a call whose fate is unknown is written BEFORE anything
	// else is decided: a deadline that arrives in the same moment must not be
	// able to erase the fact that somebody may have received a message.
	var attemptRevision sql.NullInt64
	var attemptVersion int
	if err := tx.QueryRowContext(ctx, `
		SELECT applied_revision, COALESCE(completion_fingerprint_version, 0)
		FROM outbound_attempts WHERE id = $1`, attemptID).
		Scan(&attemptRevision, &attemptVersion); err != nil {
		return nil, err
	}

	// Closed under the protocol the attempt was opened with: the worker that
	// may yet come back will compute its own conclusion the same way, and the
	// two have to be comparable.
	conclusion, err := leaseLostFingerprint(attemptVersion)
	if err != nil {
		return nil, err
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE outbound_attempts
		SET finished_at = now(), outcome = 'ambiguous', finish_reason = 'lease_lost',
		    error_class = 'lease_lost',
		    completion_fingerprint = $2
		WHERE id = $1 AND finished_at IS NULL`, attemptID, conclusion)
	if err != nil {
		return nil, fmt.Errorf("close the abandoned attempt: %w", err)
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		// Somebody closed it between the scan and the lock.
		return nil, nil
	}

	transition, err := outbound.Decide(outbound.Input{
		Intent:          *intent,
		Trigger:         outbound.TriggerRecoverStale,
		AttemptRevision: nullableRevision(attemptRevision),
		Expired:         expired,
	})
	if err != nil {
		return nil, err
	}
	// The worker died, and an event about this commitment's call may have
	// come in while it held the request: it was applied to the object and is
	// not coming again. A call known to have taken place settles the
	// commitment here, as Finalize would have.
	if settled, discharged, err := dischargedByEarlierCallTx(ctx, tx, *intent); err != nil {
		return nil, err
	} else if discharged {
		transition = settled
	}

	backoff, err := outbound.BackoffFor(intent.Family, intent.FailureStreak+1)
	if err != nil {
		return nil, outboundContractf("%v", err)
	}
	if err := applyTransitionTx(ctx, tx, transitionWrite{
		Intent:          *intent,
		Transition:      transition,
		Backoff:         backoff,
		AppliedRevision: nullableRevision(attemptRevision),
		Actor:           outbound.ActorRecovery,
		Reason:          "the lease expired with an attempt in flight",
	}); err != nil {
		return nil, err
	}
	// And a call known to be ringing, or known not to have happened, decides
	// the repeat the recovery just scheduled - the same question Finalize asks.
	if intent.CompletionMode == outbound.CompletionOnProviderReceipt && transition.To == outbound.StatusPending {
		after, err := readIntentTx(ctx, tx, intent.ID)
		if err != nil {
			return nil, err
		}
		moved, err := reviewReceiptTx(ctx, tx, *after, false)
		if err != nil {
			return nil, err
		}
		if moved.To != "" {
			transition = moved
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	countTerminal(intent.Family, transition.To)
	return &outbound.Recovered{
		IntentID: intentID, AttemptID: attemptID,
		To: transition.To, Row: transition.Row,
	}, nil
}

// leaseLostFingerprint is the conclusion recovery records: an ambiguous outcome
// and nothing else known about it.
func leaseLostFingerprint(version int) ([]byte, error) {
	class := "lease_lost"
	return (keys.Completion{
		Outcome:    keys.OutcomeAmbiguous,
		ErrorClass: &class,
	}).Fingerprint(version)
}

// BeginAttempt opens one attempt, or records why none was made.
//
// The attempt row is written BEFORE the network is touched, which is the
// promise the whole domain rests on: every call that might have happened has a
// record that says so. The converse does not hold - a record whose process died
// before the call is legitimate, and is exactly why an abandoned attempt can
// only be resolved as ambiguous.
func (s *Store) BeginAttempt(ctx context.Context,
	req outbound.BeginAttemptRequest) (outbound.BeginAttemptResult, error) {

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return outbound.BeginAttemptResult{}, err
	}
	defer tx.Rollback()

	if err := setLockTimeoutTx(ctx, tx, s.lockTimeout); err != nil {
		return outbound.BeginAttemptResult{}, err
	}

	// A satellite refused because its card ended without a message is checked
	// against the card again, under the card's shared lock, taken BEFORE the
	// satellite's own - the order is parent, then satellite, everywhere. The
	// parent's id is immutable, so reading it without a lock first is fine.
	// A refusal that may stop the escalation writes into the alert's
	// history, so the group is taken first - before the commitment, as every
	// door that reaches the group takes it. The ordinary begin takes no such
	// lock: every attempt would otherwise wait behind an acknowledgement.
	// The flag is read from the payload before anything is locked, because
	// the lock order depends on it, and the payload does not change.
	var stopping bool
	var failedStep keys.Slot
	if req.Preparation == outbound.PreparationNoContact {
		// Nobody to reach writes a line in the alert's history, so the group
		// comes first here too. It never stops the escalation.
		unlocked, err := readIntentTx(ctx, tx, req.IntentID)
		if err != nil {
			return outbound.BeginAttemptResult{}, err
		}
		if unlocked != nil && unlocked.AlertGroupID != "" {
			if err := lockAlertGroupTx(ctx, tx, unlocked.AlertGroupID); err != nil {
				return outbound.BeginAttemptResult{}, err
			}
		}
	}
	if req.Preparation == outbound.PreparationPermanent {
		unlocked, err := readIntentTx(ctx, tx, req.IntentID)
		if err != nil {
			return outbound.BeginAttemptResult{}, err
		}
		if unlocked != nil {
			if failedStep, stopping = stopsEscalation(*unlocked); stopping {
				if err := lockAlertGroupTx(ctx, tx, unlocked.AlertGroupID); err != nil {
					return outbound.BeginAttemptResult{}, err
				}
				if afterBeginGroupLock != nil {
					afterBeginGroupLock()
				}
			}
		}
	}

	refusalStale := false
	if req.Preparation == outbound.PreparationPermanent &&
		req.ErrorClass == outbound.ParentEndedWithoutMessage {
		var parentID sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT parent_intent_id FROM outbound_intents WHERE id = $1`,
			req.IntentID).Scan(&parentID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return outbound.BeginAttemptResult{}, err
		}
		if parentID.Valid {
			if refusalStale, err = refusalIsStaleTx(ctx, tx, parentID.String); err != nil {
				return outbound.BeginAttemptResult{}, err
			}
			if afterParentCheck != nil {
				afterParentCheck()
			}
		}
	}

	// A call goes through the person's slot and the account's room, both
	// taken before the commitment: the order is slot, then the account or the
	// group, then the commitment. The person is immutable, so reading it
	// without a lock first is fine.
	var gate *callGate
	if req.Preparation == outbound.PreparationReady && req.Capacity != nil {
		unlocked, err := readIntentTx(ctx, tx, req.IntentID)
		if err != nil {
			return outbound.BeginAttemptResult{}, err
		}
		if unlocked != nil {
			if gate, err = enterCallGateTx(ctx, tx, *unlocked, *req.Capacity); err != nil {
				return outbound.BeginAttemptResult{}, err
			}
		}
	}

	intent, _, err := lockIntentTx(ctx, tx, req.IntentID)
	if err != nil {
		return outbound.BeginAttemptResult{}, err
	}
	if intent == nil {
		return outbound.BeginAttemptResult{Outcome: outbound.BeginNotFound}, nil
	}
	if req.Capacity != nil && afterCallIntentLock != nil {
		afterCallIntentLock()
	}

	var (
		token          sql.NullString
		lockedUntil    sql.NullTime
		leaseAlive     bool
		currentAttempt sql.NullString
	)
	if err := tx.QueryRowContext(ctx, `
		SELECT lease_token, locked_until,
		       COALESCE(locked_until > now(), FALSE), current_attempt_id
		FROM outbound_intents WHERE id = $1`, req.IntentID).
		Scan(&token, &lockedUntil, &leaseAlive, &currentAttempt); err != nil {
		return outbound.BeginAttemptResult{}, err
	}

	switch {
	case intent.Status == outbound.StatusSending && token.String == req.LeaseToken &&
		currentAttempt.Valid:
		// The reply to a previous begin was lost. The network is not authorised
		// twice: nothing here can prove whether the provider was already
		// called, and recovery closing the open attempt as ambiguous is the
		// conservative answer.
		return outbound.BeginAttemptResult{
			Outcome: outbound.BeginUncertain, AttemptID: currentAttempt.String,
		}, nil

	case intent.Status.Terminal() || intent.Status == outbound.StatusManualReview:
		return outbound.BeginAttemptResult{Outcome: outbound.BeginIntentFinalized}, nil

	case intent.Status != outbound.StatusPending || !token.Valid ||
		token.String != req.LeaseToken || !leaseAlive:
		return outbound.BeginAttemptResult{Outcome: outbound.BeginLeaseLost}, nil
	}

	if req.Preparation == outbound.PreparationReady && intent.Provider == keys.ProviderPhone && gate == nil {
		return outbound.BeginAttemptResult{}, outboundContractf(
			"call %s was prepared without its account's limits", intent.ID)
	}
	if gate != nil {
		var wait time.Duration
		switch {
		case gate.slot == slotBusy:
			// Somebody else's call to the person is under way. The claim
			// will not take this one again until that call has ended.
		case gate.slot == slotWindow:
			req.Preparation = outbound.PreparationCoalesced
			req.ErrorClass = "coalesced"
			// The covering id travels with the transition. The summary names
			// it too, for a person reading the attempt, and is not where the
			// timeline reads it back from.
			req.CoveredByIntentID = gate.owner
			req.Summary = fmt.Sprintf("the person was called within the last %s, for commitment %s",
				outbound.PhoneSlotWindow, gate.owner)
		case gate.refused != nil:
			// The account is full. Its room comes back when a call ends,
			// which nothing announces, so the call asks again soon rather
			// than at the end of somebody's hold.
			wait = min(gate.refused.RetryAfter, outbound.PhoneCapacityRecheck)
		}
		if req.Preparation == outbound.PreparationReady && (gate.slot == slotBusy || gate.refused != nil) {
			// A held slot ends a capacity wait. Only the account being full
			// starts one, and a repeat of that refusal leaves the start where
			// it is.
			if err := waitForCallTx(ctx, tx, req.IntentID, wait, gate.slot != slotBusy && gate.refused != nil); err != nil {
				return outbound.BeginAttemptResult{}, err
			}
			if err := tx.Commit(); err != nil {
				return outbound.BeginAttemptResult{}, err
			}
			return outbound.BeginAttemptResult{Outcome: outbound.BeginWaiting}, nil
		}
	}

	// Whether this build can read the commitment at all, before its answer and
	// before the caller's.
	//
	// A channel prepares BEFORE this call and decodes the payload to do it, so
	// a shape this build has no decoder for comes back as "permanently
	// unreadable" from every channel there is. Recorded as given, that ends a
	// commitment a newer build renders perfectly well - and a rollback would
	// then kill exactly the work the newer build had admitted. The one question
	// that does not depend on any channel is asked here instead, and it decides
	// whether a refusal may be recorded at all.
	form, digest, err := executableHere(*intent)
	if err == nil && refusalStale {
		// The card is alive again, or has a message after all: the refusal
		// was true when the worker read the card and is not any more. Nothing
		// is recorded; the satellite goes back to the queue, and the claim's
		// own predicate decides again.
		if err := releaseForRetryTx(ctx, tx, req.IntentID); err != nil {
			return outbound.BeginAttemptResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return outbound.BeginAttemptResult{}, err
		}
		return outbound.BeginAttemptResult{Outcome: outbound.BeginPreparedRetry}, nil
	}
	if err == nil && req.Preparation != outbound.PreparationReady {
		// A refusal comes before the STATE is read, because it is true whatever
		// the state says: nothing was going to be sent either way, and
		// reporting "the state is unreadable" for a commitment whose identity
		// is not even linked would send whoever reads it to the wrong place.
		shape, shapeErr := refusalShape(*intent)
		if shapeErr != nil {
			return outbound.BeginAttemptResult{}, shapeErr
		}
		var stop *keys.Slot
		if stopping {
			stop = &failedStep
		}
		return s.recordPreparation(ctx, tx, req, *intent, shape, stop)
	}

	var content outbound.AttemptContent
	if err == nil {
		content, err = attemptContentTx(ctx, tx, *intent, form, digest)
	}
	if err != nil {
		shape, shapeErr := refusalShape(*intent)
		if shapeErr != nil {
			return outbound.BeginAttemptResult{}, shapeErr
		}
		if errors.Is(err, ErrUndeliverable) {
			return s.refuseAttempt(ctx, tx, req, *intent, shape, "state_unreadable", err.Error())
		}
		return outbound.BeginAttemptResult{}, err
	}

	// What the call has to be, now that the state it renders has been read and
	// proved.
	plan, err := planAttempt(*intent, content)
	if err != nil {
		return outbound.BeginAttemptResult{}, err
	}

	transition, err := outbound.Decide(outbound.Input{
		Intent:      *intent,
		Trigger:     outbound.TriggerPreparation,
		Preparation: outbound.PreparationReady,
	})
	if err != nil {
		return outbound.BeginAttemptResult{}, err
	}
	if err := beginEffectsUnderstood(transition.Effects); err != nil {
		return outbound.BeginAttemptResult{}, err
	}

	var boundContext json.RawMessage
	if transition.Effects.OpenGeneration {
		// A context the channel chose - the integration a call goes through -
		// or the one the store derives for a direct message. Never both: a
		// channel that proposes one is not a Slack direct message.
		if !req.BoundContext.Empty() {
			if boundContext, err = req.BoundContext.Encode(); err != nil {
				return outbound.BeginAttemptResult{}, err
			}
		} else if boundContext, err = s.dmContextTx(ctx, tx, *intent); err != nil {
			return outbound.BeginAttemptResult{}, err
		}
	}
	effect, err := bindGenerationTx(ctx, tx, *intent, req.BoundEndpoint,
		transition.Effects.OpenGeneration, boundContext)
	if err != nil {
		if errors.Is(err, ErrUndeliverable) {
			return s.refuseAttempt(ctx, tx, req, *intent, plan, "binding_lost", err.Error())
		}
		return outbound.BeginAttemptResult{}, err
	}

	// What the message takes from the card is read here and not inside the
	// call: read there, a row this build cannot read would be an attempt that
	// never touched the network, retried on the family's backoff forever.
	// Written by this build's store, such a row is damage, and it ends the
	// commitment where a person will see it, like a state nobody can read.
	bound, err := outbound.DecodeBoundContext(effect.Context)
	if err != nil {
		return s.refuseAttempt(ctx, tx, req, *intent, plan, "bound_context_unreadable", err.Error())
	}
	if gate != nil && bound.AccountScope != gate.capacity.AccountScope {
		// The room was counted on one account and the call would go through
		// another: preparation and the binding read different things.
		return outbound.BeginAttemptResult{}, outboundContractf(
			"call %s is bound to account %q and was prepared against %q",
			intent.ID, bound.AccountScope, gate.capacity.AccountScope)
	}

	// The key this call is made under. A create carries the generation's own
	// key, which every retry of it reuses; a change carries one of its own,
	// keyed by the revision it applies - so applying a revision twice is the
	// same key twice, and a provider that deduplicates can say so. Adding the
	// generation to it would make the second application look new, which is
	// precisely the defect the key exists to reveal.
	providerKey := effect.ProviderKey
	if plan.Kind == outbound.AttemptMutation {
		revision, _ := content.Revision()
		providerKey, err = keys.MutationKey(intent.ID, plan.Operation,
			revision, intent.ProviderKeyCodecVersion)
		if err != nil {
			return outbound.BeginAttemptResult{}, err
		}
	}

	var payload json.RawMessage
	// NULL is the ordinary case here - a commitment that has not made anything
	// yet - so it is scanned as something that can be absent rather than as
	// bytes that must be there.
	var coordinates, name sql.NullString
	if err := tx.QueryRowContext(ctx,
		`SELECT payload, receipt, receipt_ref FROM outbound_intents WHERE id = $1`,
		req.IntentID).Scan(&payload, &coordinates, &name); err != nil {
		return outbound.BeginAttemptResult{}, err
	}
	var receipt json.RawMessage
	if coordinates.Valid {
		receipt = json.RawMessage(coordinates.String)
	}
	// A change to a message nobody can find is not a change anybody can make.
	// The coordinates are erased with the recipient, and a commitment that lost
	// them ends here rather than at the provider.
	if plan.Kind == outbound.AttemptMutation && (len(receipt) == 0 || name.String == "") {
		return s.refuseAttempt(ctx, tx, req, *intent, plan, "receipt_lost",
			"the message this change is for has no coordinates any more")
	}

	attemptNo, err := nextAttemptNoTx(ctx, tx, req.IntentID)
	if err != nil {
		return outbound.BeginAttemptResult{}, err
	}

	attemptID := uuid.New().String()
	fingerprintVersion := keys.CurrentCompletionFingerprintVersion()

	// The attempt first, then the commitment that points at it: the composite
	// foreign key insists the target exists, and this is the order that
	// satisfies it without deferring anything.
	//
	// The attempt records the address and key it will ACTUALLY use, which are
	// the generation's, not the ones this worker proposed. Recording the
	// proposal would leave a journal claiming a message went somewhere it
	// never went.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO outbound_attempts (
			id, intent_id, attempt_no, record_kind, generation_no, attempt_kind,
			operation, applied_revision, provider, bound_endpoint, provider_key,
			request_fingerprint, lease_token, worker_id, started_at,
			completion_fingerprint_version, bound_context)
		VALUES ($1, $2, $3, 'attempt', $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, now(), $14, $15)`,
		attemptID, req.IntentID, attemptNo, intent.GenerationNo, string(plan.Kind),
		string(plan.Operation), appliedRevision(content), intent.Provider, effect.Endpoint,
		providerKey, content.Digest(), req.LeaseToken,
		nilIfEmpty(req.WorkerID), fingerprintVersion, nullableJSON(effect.Context),
	); err != nil {
		return outbound.BeginAttemptResult{}, fmt.Errorf("open the attempt: %w", err)
	}
	if gate != nil {
		if err := takeCallSlotTx(ctx, tx, gate, *intent, attemptID); err != nil {
			return outbound.BeginAttemptResult{}, err
		}
	}

	// How long the promise took to become a call, measured by the database at
	// both ends. Only for the FIRST journal record of a commitment that was due
	// the moment it was admitted.
	//
	// Both conditions carry weight. A step the policy scheduled for later
	// waited exactly as long as it was told to, and reporting that as latency
	// would make a working escalation look like a slow one. And a commitment
	// whose first record was a REFUSAL - preparation could not be done yet -
	// went to backoff, so the call that follows is late by arrangement rather
	// than by fault; it is left unmeasured rather than counted as delay.
	var latency *float64
	if attemptNo == 1 {
		if err := tx.QueryRowContext(ctx, `
			SELECT EXTRACT(EPOCH FROM (a.started_at - b.admitted_at))::double precision
			FROM outbound_attempts a
			JOIN outbound_intents i ON i.id = a.intent_id
			JOIN outbound_batches b ON b.id = i.batch_id
			WHERE a.id = $1 AND i.not_before <= b.admitted_at`, attemptID,
		).Scan(&latency); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return outbound.BeginAttemptResult{}, fmt.Errorf("measure the admission latency: %w", err)
		}
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE outbound_intents
		SET status = 'sending', current_attempt_id = $2,
		    attempts_in_generation = attempts_in_generation + 1,
		    capacity_wait_since = NULL,
		    updated_at = now()
		WHERE id = $1`, req.IntentID, attemptID); err != nil {
		return outbound.BeginAttemptResult{}, fmt.Errorf("mark the commitment as sending: %w", err)
	}

	if transition.Effects.OpenGeneration {
		// The worker is the actor; which worker is a fact of the line, and
		// goes where facts go.
		detail, err := json.Marshal(struct {
			WorkerID string `json:"worker_id"`
		}{req.WorkerID})
		if err != nil {
			return outbound.BeginAttemptResult{}, err
		}
		if err := appendIntentEventDetailTx(ctx, tx, req.IntentID, nextEventSeq,
			"effect_bound", "the address and key of this generation are settled",
			outbound.ActorWorker, detail); err != nil {
			return outbound.BeginAttemptResult{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return outbound.BeginAttemptResult{}, err
	}

	return outbound.BeginAttemptResult{
		Outcome:                      outbound.BeginStarted,
		AttemptID:                    attemptID,
		AttemptNo:                    attemptNo,
		FirstAttemptLatency:          latency,
		GenerationNo:                 intent.GenerationNo,
		AttemptKind:                  plan.Kind,
		Operation:                    plan.Operation,
		BoundEndpoint:                effect.Endpoint,
		ProviderKey:                  providerKey,
		BoundContext:                 bound,
		Receipt:                      receipt,
		ReceiptRef:                   name.String,
		Content:                      content,
		Payload:                      payload,
		PayloadSchemaVersion:         intent.PayloadSchemaVersion,
		CompletionFingerprintVersion: fingerprintVersion,
		Intent:                       *intent,
	}, nil
}

// beginEffectsUnderstood refuses a transition asking for something this path
// cannot write.
//
// Opening an attempt is not a status change: it inserts the journal row, points
// the commitment at it and counts it, none of which the shared writer can
// express - so this is the one path that applies its own transition, and the
// one place an effect could be dropped without anybody noticing. If T4 ever
// grows a second effect, this says so loudly instead of sending a message with
// half a rule applied.
func beginEffectsUnderstood(e outbound.Effects) error {
	rest := e
	rest.OpenGeneration = false
	if rest != (outbound.Effects{}) {
		return outboundContractf(
			"starting an attempt cannot write the effects %+v this transition asks for", rest)
	}
	return nil
}

// plannedAttempt is what a call has to be. Every field of it is derived from
// the commitment's own state, which is what makes the identity of the effect
// something the system decides rather than something a worker reports.
type plannedAttempt struct {
	Kind      outbound.AttemptKind
	Operation outbound.Operation
}

// planAttempt decides the shape of the next call.
//
// Two questions, answered from durable state rather than from anything a worker
// says. Is there something out there already - the receipt - and if so, is the
// state it has to be brought to the last one this commitment will ever apply.
//
//	no receipt                  create    send
//	receipt, state not final    mutation  update
//	receipt, state final        mutation  resolve
//
// The revision is not here. It comes from the state the attempt renders, read
// under the same lock, so the content and the key that names it cannot
// disagree.
//
// A resolve and an update make the same call to the same provider - the
// difference is in the journal and in the key, and in what the commitment does
// afterwards. Only the state may say which it is: a worker that could declare
// an attempt final would be able to retire a card the alert is still using.
func planAttempt(intent outbound.Intent, content outbound.AttemptContent) (plannedAttempt, error) {
	if !intent.HasReceipt {
		// The verb of a first effect is the kind's: a message is sent, an
		// event is delivered. Read from the row, not assumed - a webhook
		// journalled as "send" would be counted with the pages.
		operation, err := outbound.CreateOperationOf(intent.KeyKind)
		if err != nil {
			return plannedAttempt{}, outboundContractf("%v", err)
		}
		return plannedAttempt{Kind: outbound.AttemptCreate, Operation: operation}, nil
	}
	if intent.Form != outbound.FormEditable {
		// Nothing brings a one-shot back with coordinates: it is done when it
		// has them. Reaching here means a commitment was revived by something
		// that should not have been able to.
		return plannedAttempt{}, outboundContractf(
			"commitment %s already has a message and is not one anybody may change",
			intent.ID)
	}

	operation := outbound.OperationUpdate
	if content.Final() {
		operation = outbound.OperationResolve
	}
	return plannedAttempt{Kind: outbound.AttemptMutation, Operation: operation}, nil
}

// refusalShape is what the journal records for a call that never happened.
//
// It is what can be known without the state: whether the commitment was going
// to create something or change something that exists. Which change it would
// have been - an update or the last one - is a fact of the state, and a refusal
// that never read it must not claim to know. So a mutation nobody made is
// recorded as an update, and the kind carries what is actually true.
func refusalShape(intent outbound.Intent) (plannedAttempt, error) {
	if !intent.HasReceipt {
		operation, err := outbound.CreateOperationOf(intent.KeyKind)
		if err != nil {
			return plannedAttempt{}, outboundContractf("%v", err)
		}
		return plannedAttempt{Kind: outbound.AttemptCreate, Operation: operation}, nil
	}
	if intent.Form != outbound.FormEditable {
		return plannedAttempt{}, outboundContractf(
			"commitment %s already has a message and is not one anybody may change",
			intent.ID)
	}
	return plannedAttempt{
		Kind: outbound.AttemptMutation, Operation: outbound.OperationUpdate,
	}, nil
}

// boundEffect is the external identity one attempt will use: where it goes and
// under what key the provider may deduplicate it.
type boundEffect struct {
	Endpoint    string
	ProviderKey string
	Context     json.RawMessage
}

// bindGenerationTx settles the address and the key of the current external
// effect - once, when it opens - and hands back what every later attempt of
// that effect must reuse.
//
// This is the invariant the whole generation exists for. A retry after a doubtful
// call must ask the provider to create the SAME thing at the SAME address: if a
// recipient's identity was relinked in between, sending to the new address would
// deliver twice, to two different people, with nobody able to tell which one
// got it. So the worker's freshly resolved address is a proposal, and a bound
// generation ignores it.
//
// The context - what the message takes from a neighbouring commitment - is
// settled here too, for the same reason: read on the attempt, a retry would
// carry different bytes under the same key.
func bindGenerationTx(ctx context.Context, tx *sql.Tx, intent outbound.Intent,
	proposed string, opening bool, context json.RawMessage) (boundEffect, error) {

	if opening {
		if proposed == "" {
			return boundEffect{}, outboundContractf(
				"opening an effect for %s with no address to send to", intent.ID)
		}
		key, err := keys.CreateKey(intent.ID, intent.GenerationNo, intent.ProviderKeyCodecVersion)
		if err != nil {
			return boundEffect{}, err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE outbound_intents SET bound_endpoint = $2, create_key = $3, bound_context = $4
			WHERE id = $1`, intent.ID, proposed, key, nullableJSON(context)); err != nil {
			return boundEffect{}, fmt.Errorf("bind the effect of %s: %w", intent.ID, err)
		}
		return boundEffect{Endpoint: proposed, ProviderKey: key, Context: context}, nil
	}

	var (
		storedEndpoint, storedKey sql.NullString
		storedContext             []byte
	)
	if err := tx.QueryRowContext(ctx,
		`SELECT bound_endpoint, create_key, bound_context FROM outbound_intents WHERE id = $1`,
		intent.ID).Scan(&storedEndpoint, &storedKey, &storedContext); err != nil {
		return boundEffect{}, err
	}
	if !storedEndpoint.Valid || storedEndpoint.String == "" || !storedKey.Valid {
		return boundEffect{}, undeliverablef(
			"commitment %s has a bound effect with no address or no key", intent.ID)
	}
	return boundEffect{Endpoint: storedEndpoint.String, ProviderKey: storedKey.String,
		Context: storedContext}, nil
}

// refuseAttempt ends a commitment the store itself cannot deliver.
//
// It is the same answer a worker gives when it finds the configuration broken -
// no call was made, and none will be until somebody changes something - and it
// is recorded the same way, because it is the same fact. What differs is only
// who found out.
//
// Leaving the commitment pending would be worse than the failure it is
// refusing. The queue would hand out the same broken row forever, and the one
// door that could withdraw it - an operator decision - opens only for a
// commitment that has stopped moving. A delivery that cannot happen has to end
// somewhere a person can see it, and permanent_failed is that place.
//
// The error is not returned: it is written down. A caller told "the state of
// this alert is corrupt" can do nothing with that, while the journal entry, the
// status and the line in the alert's history reach the people who can.
func (s *Store) refuseAttempt(ctx context.Context, tx *sql.Tx,
	req outbound.BeginAttemptRequest, intent outbound.Intent, plan plannedAttempt,
	class, detail string) (outbound.BeginAttemptResult, error) {

	req.Preparation = outbound.PreparationPermanent
	req.ErrorClass = class
	req.Summary = detail
	// Stops no escalation, whatever the step's flag says: the cascade needs
	// the group taken first, and the damage this refuses is found after the
	// commitment is locked. The step ends where a person will see it; the
	// steps after it go on, and the person who repairs the row decides.
	return s.recordPreparation(ctx, tx, req, intent, plan, nil)
}

// recordPreparation writes the proof that no call was made.
//
// It is not an attempt and must never look like one: an attempt row means the
// network might have been reached, and inventing that doubt would turn a
// provable refusal into a possible duplicate.
//
// stop names the step this refusal stops the escalation at, when the caller
// took the group for it; nil otherwise.
func (s *Store) recordPreparation(ctx context.Context, tx *sql.Tx,
	req outbound.BeginAttemptRequest, intent outbound.Intent,
	plan plannedAttempt, stop *keys.Slot) (outbound.BeginAttemptResult, error) {

	transition, err := outbound.Decide(outbound.Input{
		Intent:      intent,
		Trigger:     outbound.TriggerPreparation,
		Preparation: req.Preparation,
	})
	if err != nil {
		return outbound.BeginAttemptResult{}, err
	}
	// Stamped here, from the owner the gate read in this transaction, so the
	// timeline row and the commitment move together. A later owner of the
	// slot is somebody else's call.
	transition.CoveredByIntentID = req.CoveredByIntentID

	attemptNo, err := nextAttemptNoTx(ctx, tx, req.IntentID)
	if err != nil {
		return outbound.BeginAttemptResult{}, err
	}

	outcome := string(outbound.OutcomePermanentRejection)
	if req.Preparation == outbound.PreparationTransient {
		outcome = string(outbound.OutcomeRetryableRejection)
	}

	recordID := uuid.New().String()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO outbound_attempts (
			id, intent_id, attempt_no, record_kind, generation_no, attempt_kind,
			operation, provider, worker_id, finished_at, outcome, error_class,
			response_summary, finish_reason)
		VALUES ($1, $2, $3, 'preparation', $4, $5, $6, $7, $8, now(), $9, $10, $11, 'preparation')`,
		recordID, req.IntentID, attemptNo, intent.GenerationNo, string(plan.Kind),
		string(plan.Operation), intent.Provider, nilIfEmpty(req.WorkerID),
		outcome, nilIfEmpty(req.ErrorClass), nilIfEmpty(req.Summary),
	); err != nil {
		return outbound.BeginAttemptResult{}, fmt.Errorf("record the refusal: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE outbound_intents SET attempts_in_generation = attempts_in_generation + 1
		 WHERE id = $1`, req.IntentID); err != nil {
		return outbound.BeginAttemptResult{}, err
	}

	backoff, err := outbound.BackoffFor(intent.Family, intent.FailureStreak+1)
	if err != nil {
		return outbound.BeginAttemptResult{}, outboundContractf("%v", err)
	}
	if err := applyTransitionTx(ctx, tx, transitionWrite{
		Intent:     intent,
		Transition: transition,
		Backoff:    backoff,
		Actor:      outbound.ActorWorker,
		Reason:     req.ErrorClass,
	}); err != nil {
		return outbound.BeginAttemptResult{}, err
	}
	// A transient refusal stays pending, so leaving pending does not clear
	// the capacity wait. The refusal is a different reason for waiting, and
	// the next time the account is full the clock starts again. A permanent
	// refusal and a covered call leave pending, and that transition clears it.
	if req.Preparation == outbound.PreparationTransient {
		if _, err := tx.ExecContext(ctx, `
			UPDATE outbound_intents SET capacity_wait_since = NULL
			WHERE id = $1 AND capacity_wait_since IS NOT NULL`, req.IntentID); err != nil {
			return outbound.BeginAttemptResult{}, fmt.Errorf("end the capacity wait of %s: %w", req.IntentID, err)
		}
	}
	withdrawn := 0
	if stop != nil && transition.To == outbound.StatusPermanentFailed {
		if withdrawn, err = stopEscalationTx(ctx, tx, intent, *stop); err != nil {
			return outbound.BeginAttemptResult{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return outbound.BeginAttemptResult{}, err
	}
	// A preparation refused for good is a commitment that ended without the
	// provider ever hearing about it - no linked identity, no integration, an
	// unreadable payload. It is a door into permanent_failed like any other,
	// and the one that was missed when this counter lived in the worker: the
	// worker returns the moment Begin is not "started".
	countTerminal(intent.Family, transition.To)
	if withdrawn > 0 {
		countWithdrawn(map[string]int{intent.Family: withdrawn})
	}

	result := outbound.BeginAttemptResult{
		Outcome: outbound.BeginPreparedRetry, AttemptID: recordID, AttemptNo: attemptNo,
	}
	switch req.Preparation {
	case outbound.PreparationPermanent:
		result.Outcome = outbound.BeginPreparedPermanent
	case outbound.PreparationCoalesced:
		result.Outcome = outbound.BeginCoalesced
	}
	return result, nil
}

// FinalizeDeliveryAttempt closes an attempt and moves the commitment with it,
// in one commit that also writes to the alert group.
//
// The classification below starts from the ATTEMPT, not from the commitment's
// lease token, and the order is load-bearing: a successful finalisation clears
// the commitment's token, so a repeat after a lost commit reply has no token to
// match and would look like a stranger. What proves ownership is the token
// stored on the attempt, which nothing rewrites.
func (s *Store) FinalizeDeliveryAttempt(ctx context.Context,
	req outbound.FinalizeRequest) (outbound.FinalizeResult, error) {

	// Read before the transaction: the group, the policy and the step's flag
	// are immutable, and the lock order depends on them.
	var intentID string
	err := s.db.QueryRowContext(ctx, `SELECT intent_id FROM outbound_attempts WHERE id = $1`,
		req.AttemptID).Scan(&intentID)
	if errors.Is(err, sql.ErrNoRows) {
		return outbound.FinalizeResult{Outcome: outbound.FinalizeNotFound}, nil
	}
	if err != nil {
		return outbound.FinalizeResult{}, err
	}
	unlocked, err := readIntentTx(ctx, s.db, intentID)
	if err != nil {
		return outbound.FinalizeResult{}, err
	}
	if unlocked == nil {
		return outbound.FinalizeResult{Outcome: outbound.FinalizeNotFound}, nil
	}
	groupID, policy := unlocked.AlertGroupID, unlocked.AmbiguityPolicy

	// The group is locked first by anything that could end up writing to it: a
	// success, doubt that a policy turns into one, or a failure that stops the
	// escalation and says so in the alert's history.
	concluded := req.Conclusion.Completion()
	receipt := req.Conclusion.Receipt()

	failedStep, stopping := stopsEscalation(*unlocked)
	stopping = stopping && concluded.Outcome == keys.OutcomePermanentRejection
	// A call whose acceptance only means "queued" can be settled by this very
	// transaction whatever the outcome: an event about it may already be in,
	// and the verdict it leads to writes to the group.
	lockGroup := groupID != "" &&
		(concluded.Outcome == keys.OutcomeAccepted ||
			(concluded.Outcome == keys.OutcomeAmbiguous && policy == outbound.PolicyAssumeAccepted) ||
			stopping ||
			unlocked.CompletionMode == outbound.CompletionOnProviderReceipt)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return outbound.FinalizeResult{}, err
	}
	defer tx.Rollback()

	if err := setLockTimeoutTx(ctx, tx, s.lockTimeout); err != nil {
		return outbound.FinalizeResult{}, err
	}
	if lockGroup {
		if err := lockAlertGroupTx(ctx, tx, groupID); err != nil {
			return outbound.FinalizeResult{}, err
		}
	}

	intent, _, err := lockIntentTx(ctx, tx, intentID)
	if err != nil {
		return outbound.FinalizeResult{}, err
	}
	if intent == nil {
		return outbound.FinalizeResult{Outcome: outbound.FinalizeNotFound}, nil
	}

	var (
		attemptToken    sql.NullString
		finishedAt      sql.NullTime
		finishReason    sql.NullString
		storedPrint     []byte
		attemptRevision sql.NullInt64
		attemptVersion  int
		currentAttempt  sql.NullString
		intentToken     sql.NullString
	)
	var attemptKind string
	var keyKind keys.Kind
	if err := tx.QueryRowContext(ctx, `
		SELECT a.lease_token, a.finished_at, a.finish_reason, a.completion_fingerprint,
		       a.applied_revision, COALESCE(a.completion_fingerprint_version, 0),
		       a.attempt_kind, i.current_attempt_id, i.lease_token, i.key_kind
		FROM outbound_attempts a JOIN outbound_intents i ON i.id = a.intent_id
		WHERE a.id = $1`, req.AttemptID).
		Scan(&attemptToken, &finishedAt, &finishReason, &storedPrint,
			&attemptRevision, &attemptVersion, &attemptKind, &currentAttempt,
			&intentToken, &keyKind); err != nil {
		return outbound.FinalizeResult{}, err
	}

	// The token gate comes first. A caller that cannot prove the result is
	// theirs does not get to record a transport observation either: a false
	// "accepted" from a stranger would be indistinguishable from a real one.
	if !attemptToken.Valid || attemptToken.String != req.LeaseToken {
		if err := tx.Commit(); err != nil {
			return outbound.FinalizeResult{}, err
		}
		return outbound.FinalizeResult{Outcome: outbound.FinalizeLeaseLost}, nil
	}

	// Only now is what the caller SAID looked at, and the first thing looked at
	// is whether it said something it has no standing to say. A result reports
	// what the provider answered, never which revision it was answering about:
	// that is the attempt's own record, and a caller allowed to restate it
	// could file a real reply against a revision the message never carried.
	//
	// The order is the ladder's, not convenience: an unknown attempt is not
	// found and a stranger's token is a lost lease, whatever else their request
	// contains. Reading their claims first would answer a question about the
	// content of a request nobody has established the right to make.
	if concluded.AppliedRevision != nil {
		return outbound.FinalizeResult{}, outboundContractf(
			"a result for attempt %s names the revision it applied; only the attempt does that",
			req.AttemptID)
	}

	// What the result says about the object has to match what the attempt was.
	// The domain builds these together, so a mismatch here is a caller that
	// assembled its own - and the state it would produce is the one nothing
	// recovers from: a commitment settled as delivered with no coordinates,
	// which the next revision reads as "never sent" and creates a second
	// message for.
	//
	// Only a create is held to it, and now that changes exist the difference is
	// worth stating: a change names the object it was applied to, which the
	// commitment already holds, and records nothing of its own. Half the
	// providers say nothing at all when there was nothing to alter.
	kind, err := attemptKindOf(ctx, tx, req.AttemptID)
	if err != nil {
		return outbound.FinalizeResult{}, err
	}
	// And what the answer claims about the object is checked against what the
	// attempt was, from the row rather than from the caller. The domain refuses
	// the impossible pairs already, but this is the guard that matters: proof
	// that a message is gone is the one thing that lets an operator create a
	// second one, and it may only come from a change to a message that existed.
	// A create that recorded it would licence a duplicate of something it had
	// just made.
	if detail := concluded.ProviderResultDetail; detail != nil {
		if *detail != keys.DetailDefinitelyAbsent ||
			kind != outbound.AttemptMutation ||
			concluded.Outcome != keys.OutcomePermanentRejection {
			return outbound.FinalizeResult{}, outboundContractf(
				"attempt %s was a %s that ended %s, and states %q about the message",
				req.AttemptID, kind, concluded.Outcome, *detail)
		}
	}

	if kind == outbound.AttemptCreate && (concluded.ReceiptRef != nil) != (len(receipt) > 0) {
		return outbound.FinalizeResult{}, outboundContractf(
			"the result of attempt %s names an object it did not record, or records "+
				"one it will not name", req.AttemptID)
	}
	if concluded.Outcome == keys.OutcomeAccepted &&
		attemptKind == string(outbound.AttemptCreate) && len(receipt) == 0 {
		// The third of the three places this rule lives, asked of the kind
		// read off the row: a message that was made has coordinates, a POST
		// that was accepted has none to give.
		names, err := outbound.AcceptanceNamesObject(keyKind)
		if err != nil {
			return outbound.FinalizeResult{}, outboundContractf("attempt %s: %v", req.AttemptID, err)
		}
		if names {
			return outbound.FinalizeResult{}, outboundContractf(
				"attempt %s created something and did not say what", req.AttemptID)
		}
	}

	// The result is completed from the attempt's own row before anything is
	// computed from it: the revision it applied is a fact of the record, and
	// putting it in here is what makes the fingerprint, the observation and the
	// commitment's own state describe the same thing.
	completion := concluded
	if attemptRevision.Valid {
		value := attemptRevision.Int64
		completion.AppliedRevision = &value
	}

	// Only now the fingerprint, and under the protocol the ATTEMPT was opened
	// with rather than today's. An attempt can outlive a deployment, and a
	// repeat compared across two protocols would read as a conflict - the one
	// answer that turns a lost commit reply into an incident.
	fingerprint, err := completion.Fingerprint(attemptVersion)
	if err != nil {
		return outbound.FinalizeResult{}, err
	}

	if finishedAt.Valid {
		switch finishReason.String {
		case "worker":
			if bytes.Equal(storedPrint, fingerprint) {
				if err := tx.Commit(); err != nil {
					return outbound.FinalizeResult{}, err
				}
				return outbound.FinalizeResult{Outcome: outbound.FinalizeIdempotentRepeat}, nil
			}
			if err := tx.Commit(); err != nil {
				return outbound.FinalizeResult{}, err
			}
			return outbound.FinalizeResult{Outcome: outbound.FinalizeConflict}, nil

		case "lease_lost":
			// A genuine late result from the worker that owned this attempt.
			// It may be the only evidence that the effect happened, so it is
			// kept - durably, not as a log line.
			recorded, err := recordObservationTx(ctx, tx, observation{
				AttemptID:   req.AttemptID,
				Completion:  completion,
				Receipt:     receipt,
				Summary:     req.Conclusion.Summary(),
				Fingerprint: fingerprint,
				Version:     attemptVersion,
			})
			if err != nil {
				return outbound.FinalizeResult{}, err
			}
			if err := tx.Commit(); err != nil {
				return outbound.FinalizeResult{}, err
			}
			return outbound.FinalizeResult{
				Outcome: outbound.FinalizeLeaseLost, ObservationRecorded: recorded,
			}, nil

		default:
			return outbound.FinalizeResult{}, outboundContractf(
				"attempt %s was finished by %q", req.AttemptID, finishReason.String)
		}
	}

	if !currentAttempt.Valid || currentAttempt.String != req.AttemptID ||
		!intentToken.Valid || intentToken.String != attemptToken.String {
		return outbound.FinalizeResult{}, outboundContractf(
			"attempt %s is open but its commitment points elsewhere", req.AttemptID)
	}

	applied := nullableRevision(attemptRevision)

	// Whether that revision was the LAST one is a property of the stored state
	// too. Only a success needs the answer: the one doubtful outcome that
	// settles a commitment here is assume_accepted, which the machine allows
	// only for one-shot messages - and a one-shot has no later revision to be
	// waiting for.
	final := false
	if intent.Form == outbound.FormEditable && intent.GroupBound() &&
		concluded.Outcome == keys.OutcomeAccepted {
		// Only a card can apply a last revision. A one-shot message renders the
		// state its admission froze, and asking the group whether THAT was the
		// final revision compares two different things.
		stored, err := lockedSnapshotTx(ctx, tx, intent.AlertGroupID)
		if err != nil {
			return outbound.FinalizeResult{}, err
		}
		final = stored.Final && applied != nil && stored.Revision == *applied
	}

	// Whether an earlier call of this generation may still be ringing is what
	// a refusal of this one means for a call: read from the same facts as the
	// verdict, before the machine is asked.
	doubt := false
	if intent.CompletionMode == outbound.CompletionOnProviderReceipt {
		facts, err := generationFactsTx(ctx, tx, *intent)
		if err != nil {
			return outbound.FinalizeResult{}, err
		}
		doubt = facts.Unaccounted > 0 || hasKnownLiveEffect(facts)
	}
	transition, err := outbound.Decide(outbound.Input{
		Intent:            *intent,
		Trigger:           outbound.TriggerFinishAttempt,
		Outcome:           completion.Outcome,
		AttemptRevision:   applied,
		AttemptIsFinal:    final,
		DoubtInGeneration: doubt,
	})
	if err != nil {
		return outbound.FinalizeResult{}, err
	}
	// An earlier call of this commitment is already known to have taken
	// place. Whatever this request came to, the commitment is settled by that
	// call - not failed by a refusal of the repeat, and not the reason the
	// escalation stops.
	if settled, discharged, err := dischargedByEarlierCallTx(ctx, tx, *intent); err != nil {
		return outbound.FinalizeResult{}, err
	} else if discharged {
		transition = settled
	}

	// The attempt's own record. The receipt and the summary are refused if the
	// recipient has been erased - both can carry an address - while the
	// outcome, the revision and the fingerprint stay: they are the audit, and
	// they name nobody.
	//
	// The marker is read from the commitment inside this statement rather than
	// from what was loaded earlier, so an erasure committing in between cannot
	// be undone by a result that was already in flight.
	if _, err := tx.ExecContext(ctx, `
		UPDATE outbound_attempts a
		SET finished_at = now(), outcome = $2, error_class = $3, provider_status = $4,
		    receipt = CASE WHEN i.recipient_erased_at IS NULL THEN $5::jsonb ELSE NULL END,
		    receipt_recorded = ($5::jsonb IS NOT NULL),
		    receipt_redacted_at = CASE
		        WHEN $5::jsonb IS NOT NULL AND i.recipient_erased_at IS NOT NULL THEN now()
		        ELSE NULL END,
		    response_summary = CASE WHEN i.recipient_erased_at IS NULL THEN $6 ELSE NULL END,
		    finish_reason = 'worker',
		    completion_fingerprint = $7,
		    provider_result_detail = $8
		FROM outbound_intents i
		WHERE a.id = $1 AND a.finished_at IS NULL AND i.id = a.intent_id`,
		req.AttemptID, string(completion.Outcome), completion.ErrorClass,
		completion.ProviderStatus, nullableJSON(receipt), nilIfEmpty(req.Conclusion.Summary()),
		fingerprint, detailOf(completion.ProviderResultDetail),
	); err != nil {
		return outbound.FinalizeResult{}, fmt.Errorf("close the attempt: %w", err)
	}

	// The attempt keeps what the provider said; the commitment keeps what it is
	// aimed at. A change never writes coordinates back: it did not make that
	// message, and a provider repeating them - or, when it is wrong, somebody
	// else's - must not be able to move the card.
	settledReceipt, settledRef := receipt, completion.ReceiptRefOrEmpty()
	if kind == outbound.AttemptMutation {
		settledReceipt, settledRef = nil, ""
	}

	backoff, err := outbound.BackoffFor(intent.Family, intent.FailureStreak+1)
	if err != nil {
		return outbound.FinalizeResult{}, outboundContractf("%v", err)
	}
	if err := applyTransitionTx(ctx, tx, transitionWrite{
		Intent:          *intent,
		Transition:      transition,
		Backoff:         backoff,
		AppliedRevision: applied,
		AttemptIsFinal:  final,
		Receipt:         settledReceipt,
		ReceiptRef:      settledRef,
		Actor:           outbound.ActorWorker,
	}); err != nil {
		return outbound.FinalizeResult{}, err
	}
	withdrawn := 0
	if stopping && transition.To == outbound.StatusPermanentFailed {
		if withdrawn, err = stopEscalationTx(ctx, tx, *intent, failedStep); err != nil {
			return outbound.FinalizeResult{}, err
		}
	}

	// A call the provider only queued. The object it made is written now, and
	// the question every door asks is asked here too: an event that overtook
	// this answer may already have said how the call ended, or that the
	// doubtful call this attempt leaves behind is ringing.
	if intent.CompletionMode == outbound.CompletionOnProviderReceipt {
		if completion.Outcome == keys.OutcomeAccepted {
			if err := recordAcceptedEffectTx(ctx, tx, *intent, req.AttemptID, settledRef); err != nil {
				return outbound.FinalizeResult{}, err
			}
		}
		if transition.To == outbound.StatusAwaitingReceipt || transition.To == outbound.StatusPending {
			after, err := readIntentTx(ctx, tx, intent.ID)
			if err != nil {
				return outbound.FinalizeResult{}, err
			}
			moved, err := reviewReceiptTx(ctx, tx, *after, false)
			if err != nil {
				return outbound.FinalizeResult{}, err
			}
			if moved.To != "" {
				transition = moved
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return outbound.FinalizeResult{}, err
	}
	countTerminal(intent.Family, transition.To)
	if withdrawn > 0 {
		countWithdrawn(map[string]int{intent.Family: withdrawn})
	}
	return outbound.FinalizeResult{
		Outcome: outbound.FinalizeFinalized, To: transition.To, Row: transition.Row,
	}, nil
}

// observation is a late result on its way to being kept: the conclusion as the
// record has it, and the fingerprint of exactly that.
type observation struct {
	AttemptID   string
	Completion  keys.Completion
	Receipt     json.RawMessage
	Summary     string
	Fingerprint []byte
	Version     int
}

// recordObservationTx keeps a late result for an attempt somebody else closed.
//
// Identity is the attempt and the kind; the fingerprint is content. Two
// contradicting late results are a conflict rather than two truths, and the
// first one stands.
//
// What is stored is the completion as canonicalised from the attempt, so the
// row and the fingerprint that indexes it cannot describe two different things.
func recordObservationTx(ctx context.Context, tx *sql.Tx, o observation) (bool, error) {
	var storedPrint []byte
	err := tx.QueryRowContext(ctx, `
		SELECT completion_fingerprint FROM outbound_attempt_observations
		WHERE attempt_id = $1 AND observation_kind = 'late_finalize'`, o.AttemptID).
		Scan(&storedPrint)
	switch {
	case err == nil:
		if bytes.Equal(storedPrint, o.Fingerprint) {
			return true, nil
		}
		return false, outboundContractf(
			"two different late results for attempt %s", o.AttemptID)
	case errors.Is(err, sql.ErrNoRows):
	default:
		return false, err
	}

	// A late result is proof that the effect happened, and it is kept as
	// proof - but a late result about an erased recipient is kept WITHOUT its
	// coordinates. This is the third door an address could come back through:
	// the worker whose lease recovery took, answering after everything else
	// had finished.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO outbound_attempt_observations (
			id, attempt_id, observation_kind, outcome, error_class, provider_status,
			receipt, receipt_recorded, receipt_redacted_at,
			applied_revision, provider_result_detail, response_summary,
			completion_fingerprint, completion_fingerprint_version)
		SELECT $1, $2, 'late_finalize', $3, $4, $5,
		       CASE WHEN i.recipient_erased_at IS NULL THEN $6::jsonb ELSE NULL END,
		       ($6::jsonb IS NOT NULL),
		       CASE WHEN $6::jsonb IS NOT NULL AND i.recipient_erased_at IS NOT NULL
		            THEN now() ELSE NULL END,
		       $7, $8,
		       CASE WHEN i.recipient_erased_at IS NULL THEN $9 ELSE NULL END,
		       $10, $11
		FROM outbound_attempts a JOIN outbound_intents i ON i.id = a.intent_id
		WHERE a.id = $2`,
		uuid.New().String(), o.AttemptID, string(o.Completion.Outcome),
		o.Completion.ErrorClass, o.Completion.ProviderStatus,
		nullableJSON(o.Receipt), o.Completion.AppliedRevision,
		detailOf(o.Completion.ProviderResultDetail), nilIfEmpty(o.Summary),
		o.Fingerprint, o.Version,
	); err != nil {
		return false, fmt.Errorf("keep the late result: %w", err)
	}
	return true, nil
}

// attemptKindOf says what the attempt being closed was trying to do. It is read
// from the row rather than taken from the caller: what a result has to prove
// depends on it, and a worker that could state it could state the easier rule.
func attemptKindOf(ctx context.Context, tx *sql.Tx, attemptID string) (outbound.AttemptKind, error) {
	var kind string
	if err := tx.QueryRowContext(ctx,
		`SELECT attempt_kind FROM outbound_attempts WHERE id = $1`, attemptID).
		Scan(&kind); err != nil {
		return "", fmt.Errorf("read what attempt %s was doing: %w", attemptID, err)
	}
	return outbound.AttemptKind(kind), nil
}

// detailOf is the typed thing an answer proved about the object, for the column
// that keeps it.
//
// Almost always nothing. The one this build writes is proof that the object is
// gone, and it is written because it exists only at the moment of the attempt:
// an operator deciding weeks later whether a second message may be created has
// nothing else to read.
func detailOf(detail *keys.ProviderResultDetail) any {
	if detail == nil {
		return nil
	}
	return string(*detail)
}

// appliedRevision is what the attempt row records as the revision it applies,
// and NULL when the commitment has no revisions at all.
//
// Not zero. A commitment drawn from its own payload has no series to be at a
// position in, and a row saying it applied revision 0 would be claiming to have
// caught up with a state nobody ever froze.
func appliedRevision(content outbound.AttemptContent) any {
	if revision, has := content.Revision(); has {
		return revision
	}
	return nil
}

// nullableRevision keeps "this attempt applied no revision" distinct from "it
// applied revision zero". The first is a commitment drawn from its own payload,
// which has no revisions at all; the second is the first state of one that has.
func nullableRevision(value sql.NullInt64) *int64 {
	if !value.Valid {
		return nil
	}
	revision := value.Int64
	return &revision
}

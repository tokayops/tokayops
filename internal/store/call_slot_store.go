package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/tokayops/tokayops/internal/outbound"
	"github.com/tokayops/tokayops/internal/outbound/keys"
)

// A person's call slot: not more than one call to them at a time, and not more
// than one in a window.
//
// Whether the slot is held is never stored. It is read from the owner - the
// commitment whose attempt took the slot last - and from that commitment's
// attempts:
//
//	busy    the owner has not ended: it is ringing, waiting for its outcome,
//	        or due to try again
//	window  the owner has ended, and one of its attempts that may have put a
//	        call through began within the window
//	free    everything else: nobody owns it, the owner is the asker, the owner
//	        is gone, or none of its calls can have rung lately
//
// "May have put a call through" is an attempt that reached the provider - its
// request is open, was accepted, or ended in doubt - whose object is not known
// not to have happened. A call that failed, or that was taken back, leaves the
// slot free; a call that rang, one whose outcome never came, and one whose
// request was lost hold the window.
//
// One fragment, read by the claim, the queue's measures and the begin, so the
// three cannot disagree about what the slot says. It joins as call_slot and
// returns nothing for any provider but the phone.
var callSlotJoins = fmt.Sprintf(`
	LEFT JOIN LATERAL (
		SELECT slot.owner_intent_id AS owner,
		       CASE
		         WHEN owner.status NOT IN (%[1]s) THEN 'busy'
		         WHEN EXISTS (
		           SELECT 1 FROM outbound_attempts rang
		           WHERE rang.intent_id = owner.id AND rang.record_kind = 'attempt'
		             AND rang.started_at > now() - make_interval(secs => %[2]d)
		             AND (rang.finished_at IS NULL OR rang.outcome IN ('accepted', 'ambiguous'))
		             AND NOT EXISTS (
		               SELECT 1 FROM outbound_effects gone
		               WHERE gone.attempt_id = rang.id AND gone.state IN ('not_placed', 'withdrawn')))
		         THEN 'window'
		         ELSE 'free'
		       END AS state
		FROM call_slots slot
		JOIN outbound_intents owner ON owner.id = slot.owner_intent_id
		WHERE due.provider = '%[3]s' AND slot.user_id = due.target_ref
		  AND slot.owner_intent_id <> due.id) call_slot ON TRUE`,
	terminalStatusList, int(outbound.PhoneSlotWindow/time.Second), keys.ProviderPhone)

// callSlotMayGo keeps a call whose person's slot is held out of the claim. A
// call in the window is taken: it ends at once, covered by the call before it.
const callSlotMayGo = `
	AND call_slot.state IS DISTINCT FROM 'busy'`

// beforeCallSlotLock is a test hook, called once a call's transaction is open
// and before the person's slot is locked. now() is already frozen. The slot
// is not held yet, so another call can still record a capacity wait.
var beforeCallSlotLock func()

// afterCallIntentLock is a test hook, called by the begin of a call once it
// holds the commitment - and, by then, the slot and the group or the account.
var afterCallIntentLock func()

// The slot's three answers.
const (
	slotFree   = "free"
	slotWindow = "window"
	slotBusy   = "busy"
)

// callGate is what a call found at the door, under the locks it took: the
// person's slot and, when the slot is free, the account's room.
type callGate struct {
	slot  string
	owner string

	capacity outbound.CallCapacity
	refused  *PhoneCallRefused
	now      time.Time
}

// enterCallGateTx takes a call's locks in their order - the person's slot,
// then the account's capacity row or the alert group - and reads what they
// say. Nothing is written but the slot's row on first use.
//
// The account is locked only for a call that may go: a call covered by the
// window writes a line in the alert's history instead, and takes the group.
func enterCallGateTx(ctx context.Context, tx *sql.Tx, intent outbound.Intent,
	capacity outbound.CallCapacity) (*callGate, error) {

	if capacity.AccountScope == "" || capacity.CPS < 1 || capacity.MaxConcurrent < 1 {
		return nil, outboundContractf("call %s was prepared without its account's limits: %+v", intent.ID, capacity)
	}
	if beforeCallSlotLock != nil {
		beforeCallSlotLock()
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO call_slots (user_id) VALUES ($1) ON CONFLICT DO NOTHING`, intent.TargetRef); err != nil {
		return nil, fmt.Errorf("make the call slot of %s: %w", intent.TargetRef, err)
	}
	if _, err := tx.ExecContext(ctx,
		`SELECT 1 FROM call_slots WHERE user_id = $1 FOR UPDATE`, intent.TargetRef); err != nil {
		return nil, fmt.Errorf("lock the call slot of %s: %w", intent.TargetRef, err)
	}

	gate := &callGate{capacity: capacity}
	var owner sql.NullString
	var state sql.NullString
	// Constants joined: the slot's fragment; the commitment comes in as parameters.
	// nosemgrep: go.lang.security.audit.database.string-formatted-query.string-formatted-query
	err := tx.QueryRowContext(ctx, `
		SELECT call_slot.state, call_slot.owner
		FROM (SELECT $1::text AS id, $2::text AS provider, $3::text AS target_ref) due
		`+callSlotJoins, intent.ID, intent.Provider, intent.TargetRef).Scan(&state, &owner)
	if err != nil {
		return nil, fmt.Errorf("read the call slot of %s: %w", intent.TargetRef, err)
	}
	gate.slot, gate.owner = slotFree, owner.String
	if state.Valid {
		gate.slot = state.String
	}

	switch gate.slot {
	case slotWindow:
		if intent.AlertGroupID != "" {
			if err := lockAlertGroupTx(ctx, tx, intent.AlertGroupID); err != nil {
				return nil, err
			}
		}
	case slotFree:
		nextFree, now, err := lockAccountTx(ctx, tx, capacity.AccountScope)
		if err != nil {
			return nil, err
		}
		gate.now = now
		if gate.refused, err = accountCapacityTx(ctx, tx, capacity.AccountScope,
			capacity.MaxConcurrent, now, nextFree); err != nil {
			return nil, err
		}
	}
	return gate, nil
}

// takeCallSlotTx spends what the gate found free on the attempt just opened:
// the account's room, held until the call is over, and the person's slot.
func takeCallSlotTx(ctx context.Context, tx *sql.Tx, gate *callGate, intent outbound.Intent,
	attemptID string) error {

	if _, err := spendAccountTx(ctx, tx, accountSpend{
		// No person on it: the allowance counts only the calls people ask
		// for, and the attempt already says who this one was to.
		AccountScope: gate.capacity.AccountScope, CPS: gate.capacity.CPS, Purpose: "delivery",
		AttemptID: attemptID, Now: gate.now, Hold: outbound.PhoneReceiptDeadline,
	}); err != nil {
		return fmt.Errorf("reserve the account's room for %s: %w", intent.ID, err)
	}
	// The mark ends every capacity wait for this person without touching their
	// commitments. This call already holds its own. An earlier step that
	// failed and stops the escalation holds its own and is waiting to lock
	// this one. Updating those rows from here closes the cycle.
	//
	// clock_timestamp(), not now(). now() is the start of this transaction,
	// and the slot was locked later. A wait recorded in between, by a
	// transaction that started after this one and committed before the lock,
	// would otherwise look newer than the mark.
	if _, err := tx.ExecContext(ctx, `
		UPDATE call_slots
		SET owner_intent_id = $2, taken_at = now(), capacity_wait_ended_at = clock_timestamp()
		WHERE user_id = $1`,
		intent.TargetRef, intent.ID); err != nil {
		return fmt.Errorf("take the call slot of %s: %w", intent.TargetRef, err)
	}
	return nil
}

// waitForCallTx sends a call back to the queue untouched: no attempt, no
// record, the lease given up. The claim's own predicate decides when it is
// taken again - for a held slot, once the owner ends; for a full account,
// after the wait given.
//
// capacityWait is the account being full. Only that wait starts the clock,
// and only while the clock is not already running: the recheck a few seconds
// later is the same statement and must not move the start. A held slot is a
// different wait. A lease taken while the slot was free can still arrive
// here after somebody else took it, and that arrival ends the clock.
func waitForCallTx(ctx context.Context, tx *sql.Tx, intentID string, after time.Duration, capacityWait bool) error {
	// A start older than the slot's mark is not a wait any more: another call
	// took the slot and left the column where it was, because clearing it
	// would lock a row this transaction must not wait for. The next time the
	// account is full, that old start is replaced. A recheck of a start that
	// is still live keeps it.
	//
	// A new start is clock_timestamp(), read in this statement under the slot
	// lock taken before it. now() would be the start of a transaction that
	// waited for the slot, and a mark written while it waited would hide a
	// wait that began only once the slot was free again.
	if _, err := tx.ExecContext(ctx, `
		UPDATE outbound_intents
		SET lease_token = NULL, locked_until = NULL, worker_id = NULL,
		    next_attempt_at = clock_timestamp() + make_interval(secs => $2),
		    capacity_wait_since = CASE
		        WHEN NOT $3 THEN NULL
		        WHEN capacity_wait_since IS NOT NULL
		             AND capacity_wait_since > COALESCE(
		                 (SELECT capacity_wait_ended_at FROM call_slots
		                  WHERE user_id = outbound_intents.target_ref),
		                 '-infinity'::timestamptz)
		          THEN capacity_wait_since
		        ELSE clock_timestamp() END,
		    updated_at = now()
		WHERE id = $1`, intentID, after.Seconds(), capacityWait); err != nil {
		return fmt.Errorf("send %s back to wait for its call: %w", intentID, err)
	}
	return nil
}

// How late a phone call's receipt, and how old an unmatched provider event,
// before the call gauges count them. The rules wait on top of these ages:
// CallReceiptStuck holds for five minutes once the gauge is above zero, and
// CallEventsUnmatched holds for fifteen. The capacity-wait gauge reports the
// age itself; its two minutes live in the rule.
const (
	callReceiptOverdue    = 5 * time.Minute
	callEventUnmatchedAge = 15 * time.Minute
)

// readCallGauges is the three call series the collector reads from the
// database. Each is one statement, in the snapshot's order, so a scrape that
// gives up cancels the one it is on and the collector reports none of them.
//
// Ages are the database's. Taken from the process clock they would report the
// drift between two machines as a wait.
func (s *Store) readCallGauges(ctx context.Context) (overdue, unmatched int, capacityWait float64, err error) {
	snapshotStep(11)
	if err = s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM outbound_intents
		WHERE provider = $1 AND status = 'awaiting_receipt'
		  AND receipt_deadline < now() - make_interval(secs => $2)`,
		keys.ProviderPhone, callReceiptOverdue.Seconds()).Scan(&overdue); err != nil {
		return 0, 0, 0, fmt.Errorf("call receipt overdue query: %w", err)
	}

	snapshotStep(12)
	if err = s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM outbound_provider_events
		WHERE state = 'unmatched'
		  AND received_at < now() - make_interval(secs => $1)`,
		callEventUnmatchedAge.Seconds()).Scan(&unmatched); err != nil {
		return 0, 0, 0, fmt.Errorf("unmatched provider events query: %w", err)
	}

	snapshotStep(13)
	// Pending only. A row that has left pending is not waiting, even if a
	// writer forgot to clear the column. A start at or before the person's
	// slot mark is not waiting either: a call took the slot and ended those
	// waits without writing the commitments. Nobody waiting reports zero, so
	// a wait that has ended stops ringing instead of keeping its last age.
	if err = s.db.QueryRowContext(ctx, `
		SELECT COALESCE(EXTRACT(EPOCH FROM (now() - MIN(i.capacity_wait_since))), 0)::double precision
		FROM outbound_intents i
		LEFT JOIN call_slots slot ON slot.user_id = i.target_ref
		WHERE i.provider = $1 AND i.status = 'pending' AND i.capacity_wait_since IS NOT NULL
		  AND i.capacity_wait_since > COALESCE(slot.capacity_wait_ended_at, '-infinity'::timestamptz)`,
		keys.ProviderPhone).Scan(&capacityWait); err != nil {
		return 0, 0, 0, fmt.Errorf("call capacity wait query: %w", err)
	}
	return overdue, unmatched, capacityWait, nil
}

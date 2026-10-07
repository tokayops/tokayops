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
	if _, err := tx.ExecContext(ctx,
		`UPDATE call_slots SET owner_intent_id = $2, taken_at = now() WHERE user_id = $1`,
		intent.TargetRef, intent.ID); err != nil {
		return fmt.Errorf("take the call slot of %s: %w", intent.TargetRef, err)
	}
	return nil
}

// waitForCallTx sends a call back to the queue untouched: no attempt, no
// record, the lease given up. The claim's own predicate decides when it is
// taken again - for a held slot, once the owner ends; for a full account,
// after the wait given.
func waitForCallTx(ctx context.Context, tx *sql.Tx, intentID string, after time.Duration) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE outbound_intents
		SET lease_token = NULL, locked_until = NULL, worker_id = NULL,
		    next_attempt_at = clock_timestamp() + make_interval(secs => $2), updated_at = now()
		WHERE id = $1`, intentID, after.Seconds()); err != nil {
		return fmt.Errorf("send %s back to wait for its call: %w", intentID, err)
	}
	return nil
}

package store

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/tokayops/tokayops/internal/outbound"
)

// The clock on a call that is waiting for account capacity. It starts once,
// it is not moved by the recheck, and any change of why the call is waiting
// ends it so the next refusal starts a new interval.

func capacityWaitSince(t *testing.T, s *Store, intentID string) (time.Time, bool) {
	t.Helper()
	var at sql.NullTime
	if err := s.db.QueryRow(`SELECT capacity_wait_since FROM outbound_intents WHERE id = $1`,
		intentID).Scan(&at); err != nil {
		t.Fatalf("read the capacity wait of %s: %v", intentID, err)
	}
	if !at.Valid {
		return time.Time{}, false
	}
	return at.Time, true
}

func beginAtCapacity(t *testing.T, s *Store, intentID string, limit int) outbound.BeginAttemptResult {
	t.Helper()
	exec(t, s, `UPDATE outbound_intents SET next_attempt_at = now() WHERE id = $1`, intentID)
	result, err := s.BeginAttempt(context.Background(), outbound.BeginAttemptRequest{
		IntentID: intentID, LeaseToken: claimCall(t, s, intentID), WorkerID: "worker-1",
		Preparation: outbound.PreparationReady, BoundEndpoint: "+79161234567",
		BoundContext: testAccount,
		Capacity:     &outbound.CallCapacity{AccountScope: testAccount.AccountScope, CPS: 1000, MaxConcurrent: limit},
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// holdTheAccount places one call on the shared test account and leaves it
// waiting for its outcome, which is what fills an account whose limit is one.
func holdTheAccount(t *testing.T, s *Store, person, sid string) (intentID, attemptID string) {
	t.Helper()
	_, intentID = admitCallTo(t, s, person)
	begun := placeCall(t, s, intentID, callAccepted(sid))
	return intentID, begun.AttemptID
}

func endTheCall(t *testing.T, s *Store, attemptID, sid string) {
	t.Helper()
	hear(t, s, callEvent(attemptID, sid, "completed", seqOf(4)))
}

// A repeated refusal five seconds later does not move the start. Another call
// to the same person taking the slot clears it without claiming this one.
// After that slot is free, the next refusal writes a new start.
func TestACapacityWaitStartsOnceAndStartsAgainAfterItWasCleared(t *testing.T) {
	s := setupTestDB(t)
	_, holderAttempt := holdTheAccount(t, s, "U0002", "CA-holder")

	_, waiter := admitCallTo(t, s, "U0001")
	if got := beginAtCapacity(t, s, waiter, 1); got.Outcome != outbound.BeginWaiting {
		t.Fatalf("a call on a full account answered %s", got.Outcome)
	}
	started, ok := capacityWaitSince(t, s, waiter)
	if !ok {
		t.Fatal("the first refusal did not record when the wait started")
	}

	if got := beginAtCapacity(t, s, waiter, 1); got.Outcome != outbound.BeginWaiting {
		t.Fatalf("the recheck answered %s", got.Outcome)
	}
	again, ok := capacityWaitSince(t, s, waiter)
	if !ok || !again.Equal(started) {
		t.Fatalf("the recheck moved the start from %s to %s", started, again)
	}
	// The recheck is due again in a few seconds. Hold it out of the claims
	// that place the other calls, or one of them leases the waiter.
	exec(t, s, `UPDATE outbound_intents SET next_attempt_at = now() + interval '1 hour' WHERE id = $1`, waiter)

	endTheCall(t, s, holderAttempt, "CA-holder")
	_, covered := admitCallTo(t, s, "U0001")
	placed := placeCall(t, s, covered, callAccepted("CA-covered"))
	if _, still := capacityWaitSince(t, s, waiter); still {
		t.Fatal("the call that took the slot left the waiter's start in place")
	}
	if got := statusOf(t, s, waiter); got != outbound.StatusPending {
		t.Fatalf("clearing the wait claimed the waiter: %s", got)
	}
	var lease sql.NullString
	if err := s.db.QueryRow(`SELECT lease_token FROM outbound_intents WHERE id = $1`, waiter).Scan(&lease); err != nil {
		t.Fatal(err)
	}
	if lease.Valid {
		t.Fatal("clearing the wait left the waiter leased")
	}

	endTheCall(t, s, placed.AttemptID, "CA-covered")
	ageAttempts(t, s, covered, outbound.PhoneSlotWindow+time.Second)
	if got := slotFor(t, s, waiter); got != slotFree {
		t.Fatalf("the slot is %s after the covering call left the window", got)
	}
	holdTheAccount(t, s, "U0003", "CA-again")

	if got := beginAtCapacity(t, s, waiter, 1); got.Outcome != outbound.BeginWaiting {
		t.Fatalf("the refusal after the slot freed answered %s", got.Outcome)
	}
	restarted, ok := capacityWaitSince(t, s, waiter)
	if !ok || !restarted.After(started) {
		t.Fatalf("the new refusal continued the old wait: %s, old start %s", restarted, started)
	}
}

// A transient refusal is a different reason for waiting. It clears the start
// in its own transaction, and the next time the account is full the clock
// starts again.
func TestATransientRefusalEndsTheCapacityWait(t *testing.T) {
	s := setupTestDB(t)
	holdTheAccount(t, s, "U0002", "CA-holder")
	_, waiter := admitCallTo(t, s, "U0001")
	if got := beginAtCapacity(t, s, waiter, 1); got.Outcome != outbound.BeginWaiting {
		t.Fatalf("a call on a full account answered %s", got.Outcome)
	}
	started, ok := capacityWaitSince(t, s, waiter)
	if !ok {
		t.Fatal("the first refusal did not record when the wait started")
	}

	exec(t, s, `UPDATE outbound_intents SET next_attempt_at = now() WHERE id = $1`, waiter)
	result, err := s.BeginAttempt(context.Background(), outbound.BeginAttemptRequest{
		IntentID: waiter, LeaseToken: claimCall(t, s, waiter), WorkerID: "worker-1",
		Preparation: outbound.PreparationTransient, ErrorClass: "integrations_unreadable",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != outbound.BeginPreparedRetry {
		t.Fatalf("the refusal answered %s", result.Outcome)
	}
	if got := statusOf(t, s, waiter); got != outbound.StatusPending {
		t.Fatalf("a transient refusal left the call %s", got)
	}
	if _, still := capacityWaitSince(t, s, waiter); still {
		t.Fatal("the transient refusal left the capacity wait running")
	}

	if got := beginAtCapacity(t, s, waiter, 1); got.Outcome != outbound.BeginWaiting {
		t.Fatalf("the next refusal answered %s", got.Outcome)
	}
	restarted, ok := capacityWaitSince(t, s, waiter)
	if !ok || !restarted.After(started) {
		t.Fatalf("the next refusal continued the old wait: %s, old start %s", restarted, started)
	}
}

// Leaving pending clears the start. An acknowledgement cancels the call
// outright; a permanent refusal goes through the transition writer. Either
// way the column is empty afterwards.
func TestLeavingPendingClearsTheCapacityWait(t *testing.T) {
	t.Run("an acknowledgement", func(t *testing.T) {
		s := setupTestDB(t)
		holdTheAccount(t, s, "U0002", "CA-holder")
		group, waiter := admitCallTo(t, s, "U0001")
		if got := beginAtCapacity(t, s, waiter, 1); got.Outcome != outbound.BeginWaiting {
			t.Fatalf("a call on a full account answered %s", got.Outcome)
		}
		if _, err := s.AckAlertGroupAtomic(group, actorNamed("nina"), nil, nil); err != nil {
			t.Fatal(err)
		}
		if got := statusOf(t, s, waiter); got != outbound.StatusCanceled {
			t.Fatalf("the acknowledged call is %s", got)
		}
		if _, still := capacityWaitSince(t, s, waiter); still {
			t.Fatal("cancelling the call left the capacity wait running")
		}
	})

	t.Run("a permanent refusal", func(t *testing.T) {
		s := setupTestDB(t)
		holdTheAccount(t, s, "U0002", "CA-holder")
		_, waiter := admitCallTo(t, s, "U0001")
		if got := beginAtCapacity(t, s, waiter, 1); got.Outcome != outbound.BeginWaiting {
			t.Fatalf("a call on a full account answered %s", got.Outcome)
		}
		exec(t, s, `UPDATE outbound_intents SET next_attempt_at = now() WHERE id = $1`, waiter)
		result, err := s.BeginAttempt(context.Background(), outbound.BeginAttemptRequest{
			IntentID: waiter, LeaseToken: claimCall(t, s, waiter), WorkerID: "worker-1",
			Preparation: outbound.PreparationPermanent, ErrorClass: "binding_unusable",
		})
		if err != nil {
			t.Fatal(err)
		}
		if result.Outcome != outbound.BeginPreparedPermanent {
			t.Fatalf("the refusal answered %s", result.Outcome)
		}
		if _, still := capacityWaitSince(t, s, waiter); still {
			t.Fatal("a permanent refusal left the capacity wait running")
		}
	})
}

func callGaugeOf(t *testing.T, s *Store) (overdue, unmatched int, capacityWait float64) {
	t.Helper()
	snap, err := s.GetMetricsSnapshot(context.Background())
	if err != nil {
		t.Fatalf("read the snapshot: %v", err)
	}
	return snap.OutboundCallReceiptOverdue, snap.OutboundCallEventsUnmatched, snap.OutboundCallCapacityWaitSeconds
}

// CallReceiptStuck's gauge counts a phone call whose receipt_deadline is more
// than five minutes past. created_at and updated_at do not raise it, and a
// deadline four minutes past does not either.
func TestTheReceiptGaugeReadsTheDeadline(t *testing.T) {
	s := setupTestDB(t)
	overdue, _, _ := callGaugeOf(t, s)
	if overdue != 0 {
		t.Fatalf("an empty queue has %d calls past their deadline", overdue)
	}

	_, id := admitCallTo(t, s, "U0001")
	placeCall(t, s, id, callAccepted("CA1"))
	exec(t, s, `UPDATE outbound_intents
		SET created_at = now() - interval '2 days', updated_at = now() - interval '2 days',
		    receipt_deadline = now() - interval '4 minutes'
		WHERE id = $1`, id)
	if overdue, _, _ = callGaugeOf(t, s); overdue != 0 {
		t.Fatalf("a deadline four minutes past, with an old created_at and updated_at, counted %d", overdue)
	}

	exec(t, s, `UPDATE outbound_intents
		SET updated_at = now(), receipt_deadline = now() - interval '6 minutes'
		WHERE id = $1`, id)
	if overdue, _, _ = callGaugeOf(t, s); overdue != 1 {
		t.Fatalf("a deadline six minutes past counted %d", overdue)
	}
}

// A fresh unmatched event is not counted. One older than fifteen minutes is.
// An event that has been applied is not, however old.
func TestTheUnmatchedGaugeSkipsAFreshEvent(t *testing.T) {
	s := setupTestDB(t)
	insertEvent := func(id string, ago, state string) {
		t.Helper()
		exec(t, s, `INSERT INTO outbound_provider_events
			(id, provider, account_scope, event_id, provider_status, received_at, state)
			VALUES ($1, 'phone', 'AC1', $2, 'ringing', now() - $3::interval, $4)`,
			id, id, ago, state)
	}
	insertEvent("fresh", "1 minute", "unmatched")
	insertEvent("applied", "2 hours", "applied")
	if _, unmatched, _ := callGaugeOf(t, s); unmatched != 0 {
		t.Fatalf("a fresh unmatched event and an old applied one counted %d", unmatched)
	}
	insertEvent("old", "16 minutes", "unmatched")
	if _, unmatched, _ := callGaugeOf(t, s); unmatched != 1 {
		t.Fatalf("one event older than fifteen minutes counted %d", unmatched)
	}
}

// The capacity gauge is the age of the oldest pending phone call that is
// waiting, and zero when the only dated row has left pending.
func TestTheCapacityGaugeIsTheAgeOfAPendingWait(t *testing.T) {
	s := setupTestDB(t)
	if _, _, wait := callGaugeOf(t, s); wait != 0 {
		t.Fatalf("nobody waiting reports %v seconds", wait)
	}

	_, id := admitCallTo(t, s, "U0001")
	exec(t, s, `UPDATE outbound_intents
		SET capacity_wait_since = now() - interval '3 minutes' WHERE id = $1`, id)
	if _, _, wait := callGaugeOf(t, s); wait < 170 || wait > 190 {
		t.Fatalf("a wait of three minutes reports %v seconds", wait)
	}

	exec(t, s, `UPDATE outbound_intents SET status = 'succeeded' WHERE id = $1`, id)
	if _, _, wait := callGaugeOf(t, s); wait != 0 {
		t.Fatalf("a wait on a call that has left pending reports %v seconds", wait)
	}
}

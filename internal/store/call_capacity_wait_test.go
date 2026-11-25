package store

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/tokayops/tokayops/internal/outbound"
	"github.com/tokayops/tokayops/internal/outbound/keys"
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

// capacityWaitLive is the wait the gauge counts. A start older than the
// person's slot mark is over, even while the column still holds it: the call
// that took the slot does not write the waiting commitments.
func capacityWaitLive(t *testing.T, s *Store, intentID string) (time.Time, bool) {
	t.Helper()
	var at sql.NullTime
	err := s.db.QueryRow(`
		SELECT i.capacity_wait_since
		FROM outbound_intents i
		LEFT JOIN call_slots slot ON slot.user_id = i.target_ref
		WHERE i.id = $1 AND i.status = 'pending'
		  AND i.capacity_wait_since > COALESCE(slot.capacity_wait_ended_at, '-infinity'::timestamptz)`,
		intentID).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false
	}
	if err != nil {
		t.Fatalf("read the live capacity wait of %s: %v", intentID, err)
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
	if _, still := capacityWaitLive(t, s, waiter); still {
		t.Fatal("the call that took the slot left the waiter's wait running")
	}
	if _, _, wait := callGaugeOf(t, s); wait != 0 {
		t.Fatalf("a voided wait reports %v seconds", wait)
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

	exec(t, s, `INSERT INTO call_slots (user_id, capacity_wait_ended_at)
		VALUES ('U0001', now() - interval '1 minute')`)
	if _, _, wait := callGaugeOf(t, s); wait != 0 {
		t.Fatalf("a wait older than the slot's mark reports %v seconds", wait)
	}
	exec(t, s, `UPDATE outbound_intents
		SET capacity_wait_since = now() - interval '30 seconds' WHERE id = $1`, id)
	if _, _, wait := callGaugeOf(t, s); wait < 20 || wait > 40 {
		t.Fatalf("a wait newer than the slot's mark reports %v seconds", wait)
	}

	exec(t, s, `UPDATE outbound_intents SET status = 'succeeded' WHERE id = $1`, id)
	if _, _, wait := callGaugeOf(t, s); wait != 0 {
		t.Fatalf("a wait on a call that has left pending reports %v seconds", wait)
	}
}

// Taking the slot used to clear capacity_wait_since on every pending call to
// the person. That update runs while this call already holds its own
// commitment. An earlier step that failed and stops the escalation holds its
// own commitment and is locking this one, to withdraw it. Each waits for the
// other's row. The refusal rolls back with the deadlock, so the stop is lost.
//
// The slot records that the waits ended. The earlier step's row is not locked
// by the call that took the slot, and both transactions commit.
func TestTakingTheSlotDoesNotDeadlockWithAnEarlierStop(t *testing.T) {
	s := setupTestDB(t)
	previous := s.lockTimeout
	s.lockTimeout = 10 * time.Second
	t.Cleanup(func() {
		s.lockTimeout = previous
		afterCallIntentLock = nil
	})

	group := outboundGroup(t, s)
	earlier := dmStep("U0001", 1, true)
	later := dmStep("U0001", 2, false)
	earlier.Provider, later.Provider = keys.ProviderPhone, keys.ProviderPhone
	earlier.CompletionMode, later.CompletionMode = keys.CompletionOnProviderReceipt, keys.CompletionOnProviderReceipt
	admitOne(t, s, group, earlier, later)
	// A third call to the same person stays pending and is not part of the
	// stop. Its start has to end when the slot is taken, without this test
	// claiming it.
	_, waiter := admitCallTo(t, s, "U0001")
	exec(t, s, `UPDATE outbound_intents
		SET capacity_wait_since = now() - interval '2 minutes',
		    next_attempt_at = now() + interval '1 hour'
		WHERE id = $1`, waiter)

	var first, second, firstToken, secondToken string
	for _, leased := range claimCalls(t, s) {
		payload, err := keys.DecodeEscalationPayload(leased.Intent.PayloadSchemaVersion, leased.Intent.Payload)
		if err != nil {
			t.Fatal(err)
		}
		if payload.Slot.Index == 1 {
			first, firstToken = leased.Intent.ID, leased.LeaseToken
		} else {
			second, secondToken = leased.Intent.ID, leased.LeaseToken
		}
	}
	if first == "" || second == "" {
		t.Fatal("the claim did not return both calls")
	}
	exec(t, s, `UPDATE outbound_intents SET capacity_wait_since = now() - interval '1 minute' WHERE id = $1`, first)

	locked, resume := make(chan struct{}), make(chan struct{})
	afterCallIntentLock = func() {
		close(locked)
		<-resume
	}

	started := make(chan error, 1)
	go func() {
		_, err := s.BeginAttempt(context.Background(), outbound.BeginAttemptRequest{
			IntentID: second, LeaseToken: secondToken, WorkerID: "worker-1",
			Preparation: outbound.PreparationReady, BoundEndpoint: "+79161234567", BoundContext: testAccount,
			Capacity: &outbound.CallCapacity{AccountScope: testAccount.AccountScope, CPS: 1000, MaxConcurrent: 10},
		})
		started <- err
	}()

	select {
	case <-locked:
	case err := <-started:
		t.Fatalf("the later call finished before it held its commitment: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the later call never held its commitment")
	}

	refused := make(chan error, 1)
	go func() {
		_, err := s.BeginAttempt(context.Background(), outbound.BeginAttemptRequest{
			IntentID: first, LeaseToken: firstToken, WorkerID: "worker-2",
			Preparation: outbound.PreparationPermanent, ErrorClass: "binding_unusable",
		})
		refused <- err
	}()

	found := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		err := s.db.QueryRow(`SELECT count(*) FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND query LIKE '%batch_id = $1%'
			  AND query LIKE '%SET status = ''canceled''%'`).Scan(&n)
		if err != nil {
			close(resume)
			t.Fatal(err)
		}
		if n > 0 {
			found = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(resume)
	if !found {
		t.Error("the earlier step did not wait to lock the later call")
	}

	if err := <-started; err != nil {
		t.Errorf("the later call: %v", err)
	}
	if err := <-refused; err != nil {
		t.Errorf("the earlier step: %v", err)
	}
	if got := statusOf(t, s, first); got != outbound.StatusPermanentFailed {
		t.Errorf("the earlier step is %s", got)
	}
	if got := statusOf(t, s, waiter); got != outbound.StatusPending {
		t.Errorf("the waiting call is %s", got)
	}
	if _, live := capacityWaitLive(t, s, waiter); live {
		t.Error("the waiting call is still counted after the slot was taken")
	}
	if _, _, wait := callGaugeOf(t, s); wait != 0 {
		t.Errorf("a voided wait reports %v seconds", wait)
	}
}

// pauseBeforeTheSlot stops the next call after its transaction has started and
// before it locks the person's slot. now() is already frozen. release lets it
// continue. The hook clears itself, so a call made while this one waits is
// not paused too.
func pauseBeforeTheSlot(t *testing.T) (entered <-chan struct{}, release func()) {
	t.Helper()
	started := make(chan struct{})
	resume := make(chan struct{})
	var once sync.Once
	beforeCallSlotLock = func() {
		beforeCallSlotLock = nil
		close(started)
		<-resume
	}
	release = func() { once.Do(func() { close(resume) }) }
	t.Cleanup(func() {
		beforeCallSlotLock = nil
		release()
	})
	return started, release
}

func beginAtLimit(s *Store, intentID, token string, limit int) (outbound.BeginAttemptResult, error) {
	return s.BeginAttempt(context.Background(), outbound.BeginAttemptRequest{
		IntentID: intentID, LeaseToken: token, WorkerID: "worker-1",
		Preparation: outbound.PreparationReady, BoundEndpoint: "+79161234567",
		BoundContext: testAccount,
		Capacity:     &outbound.CallCapacity{AccountScope: testAccount.AccountScope, CPS: 1000, MaxConcurrent: limit},
	})
}

// goBegin runs one begin on the side. release is called when the test ends,
// and the begin is waited out before the next test truncates: an open
// transaction there blocks that truncate.
func goBegin(t *testing.T, s *Store, intentID, token string, limit int, release func()) (<-chan outbound.BeginAttemptResult, <-chan error) {
	t.Helper()
	started := make(chan outbound.BeginAttemptResult, 1)
	failed := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		result, err := beginAtLimit(s, intentID, token, limit)
		if err != nil {
			failed <- err
			return
		}
		started <- result
	}()
	t.Cleanup(func() {
		release()
		wg.Wait()
	})
	return started, failed
}

// now() is the start of the transaction. A call that has already begun, and
// is waiting to lock the slot, must not date the end of a capacity wait from
// that start: a wait recorded after the transaction began and before the lock
// is a real wait, and taking the slot ends it.
func TestASlotTakeVoidsAWaitThatStartedWhileItWaited(t *testing.T) {
	s := setupTestDB(t)
	_, holderAttempt := holdTheAccount(t, s, "U0002", "CA-holder")
	_, waiter := admitCallTo(t, s, "U0001")
	_, taker := admitCallTo(t, s, "U0001")
	// A claim takes every due call, up to its limit. The waiter stays out
	// until its own begin: otherwise this claim leases it, and that begin
	// cannot find it.
	exec(t, s, `UPDATE outbound_intents SET next_attempt_at = now() + interval '1 hour' WHERE id = $1`, waiter)
	takerToken := claimCall(t, s, taker)

	entered, release := pauseBeforeTheSlot(t)
	started, failed := goBegin(t, s, taker, takerToken, 10, release)
	select {
	case <-entered:
	case err := <-failed:
		t.Fatalf("the call failed before the slot: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the call never reached the slot")
	}

	if got := beginAtCapacity(t, s, waiter, 1); got.Outcome != outbound.BeginWaiting {
		t.Fatalf("the wait answered %s", got.Outcome)
	}
	if _, ok := capacityWaitSince(t, s, waiter); !ok {
		t.Fatal("the refusal did not record when the wait started")
	}

	endTheCall(t, s, holderAttempt, "CA-holder")
	release()

	select {
	case err := <-failed:
		t.Fatalf("the call: %v", err)
	case result := <-started:
		if result.Outcome != outbound.BeginStarted {
			t.Fatalf("the call answered %s", result.Outcome)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the call did not finish")
	}
	if got := statusOf(t, s, waiter); got != outbound.StatusPending {
		t.Fatalf("the waiting call is %s", got)
	}
	if got := slotFor(t, s, waiter); got != slotBusy {
		t.Fatalf("the slot is %s", got)
	}
	if _, live := capacityWaitLive(t, s, waiter); live {
		t.Fatal("a wait that started before the slot was taken is still counted")
	}
	if _, _, wait := callGaugeOf(t, s); wait != 0 {
		t.Fatalf("a voided wait reports %v seconds", wait)
	}
}

// The start of a wait is the time the slot lock is held, not the start of the
// transaction that waited for it. A mark written while this transaction was
// waiting must not hide a wait that begins only after the slot is free and
// the account is full. The recheck keeps that start.
func TestACapacityWaitStartsUnderTheSlotLock(t *testing.T) {
	s := setupTestDB(t)
	_, waiter := admitCallTo(t, s, "U0001")
	_, taker := admitCallTo(t, s, "U0001")
	// The taker is claimed only once the waiter is paused. A claim now
	// would lease both, and the taker's begin would not find its own.
	exec(t, s, `UPDATE outbound_intents SET next_attempt_at = now() + interval '1 hour' WHERE id = $1`, taker)
	waiterToken := claimCall(t, s, waiter)

	entered, release := pauseBeforeTheSlot(t)
	started, failed := goBegin(t, s, waiter, waiterToken, 1, release)
	select {
	case <-entered:
	case err := <-failed:
		t.Fatalf("the wait failed before the slot: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the wait never reached the slot")
	}

	exec(t, s, `UPDATE outbound_intents SET next_attempt_at = now() WHERE id = $1`, taker)
	placed := placeCall(t, s, taker, callAccepted("CA-taker"))
	endTheCall(t, s, placed.AttemptID, "CA-taker")
	ageAttempts(t, s, taker, outbound.PhoneSlotWindow+time.Second)
	if got := slotFor(t, s, waiter); got != slotFree {
		t.Fatalf("the slot is %s after the call left the window", got)
	}
	holdTheAccount(t, s, "U0002", "CA-holder")
	release()

	var result outbound.BeginAttemptResult
	select {
	case err := <-failed:
		t.Fatalf("the wait: %v", err)
	case result = <-started:
		if result.Outcome != outbound.BeginWaiting {
			t.Fatalf("the wait answered %s", result.Outcome)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the wait did not finish")
	}
	first, ok := capacityWaitLive(t, s, waiter)
	if !ok {
		t.Fatal("a wait that began under the slot lock is not counted")
	}
	var ended time.Time
	if err := s.db.QueryRow(`SELECT capacity_wait_ended_at FROM call_slots WHERE user_id = 'U0001'`).Scan(&ended); err != nil {
		t.Fatal(err)
	}
	if !first.After(ended) {
		t.Fatalf("the wait starts at %s, the slot was taken at %s", first, ended)
	}

	if got := beginAtCapacity(t, s, waiter, 1); got.Outcome != outbound.BeginWaiting {
		t.Fatalf("the recheck answered %s", got.Outcome)
	}
	again, ok := capacityWaitLive(t, s, waiter)
	if !ok || !again.Equal(first) {
		t.Fatalf("the recheck moved the start from %s to %s", first, again)
	}
}

package store

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/tokayops/tokayops/internal/erasure"
	"github.com/tokayops/tokayops/internal/outbound"
	"github.com/tokayops/tokayops/internal/outbound/keys"
)

// A person's call slot, through the store: what each way a call can go leaves
// the slot saying, the doors that end a call without knowing about the slot,
// a storm to one person, and an account's room.

// slotFor is what the slot says to a call that asks now, read with the
// claim's own fragment.
func slotFor(t *testing.T, s *Store, intentID string) string {
	t.Helper()
	var state sql.NullString
	if err := s.db.QueryRow(`
		SELECT call_slot.state FROM outbound_intents due `+callSlotJoins+`
		WHERE due.id = $1`, intentID).Scan(&state); err != nil {
		t.Fatalf("read the slot for %s: %v", intentID, err)
	}
	if !state.Valid {
		return slotFree
	}
	return state.String
}

// ageAttempts moves a call's attempts back in time, past the window.
func ageAttempts(t *testing.T, s *Store, intentID string, by time.Duration) {
	t.Helper()
	exec(t, s, `UPDATE outbound_attempts SET started_at = started_at - make_interval(secs => $2)
		WHERE intent_id = $1`, intentID, by.Seconds())
}

// The slot's table, row by row: each way the owner's call can go, and what a
// second call to the same person is told.
func TestTheSlotSaysWhatItsOwnersCallDid(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		owner func(t *testing.T, s *Store, agID, ownerID string)
		want  string
	}{
		{"nobody has called", nil, slotFree},
		{"a call is being placed", func(t *testing.T, s *Store, _, ownerID string) {
			beginOne(t, s, ownerID, claimCall(t, s, ownerID))
		}, slotBusy},
		{"a call waits for its outcome", func(t *testing.T, s *Store, _, ownerID string) {
			placeCall(t, s, ownerID, callAccepted("CA1"))
		}, slotBusy},
		{"a doubtful request is due again", func(t *testing.T, s *Store, _, ownerID string) {
			placeCall(t, s, ownerID, concluded(outbound.OutcomeAmbiguous, "timeout"))
		}, slotBusy},
		{"the call rang", func(t *testing.T, s *Store, _, ownerID string) {
			begun := placeCall(t, s, ownerID, callAccepted("CA1"))
			hear(t, s, callEvent(begun.AttemptID, "CA1", "no-answer", seqOf(4)))
		}, slotWindow},
		{"the call rang longer ago than the window", func(t *testing.T, s *Store, _, ownerID string) {
			begun := placeCall(t, s, ownerID, callAccepted("CA1"))
			hear(t, s, callEvent(begun.AttemptID, "CA1", "completed", seqOf(4)))
			ageAttempts(t, s, ownerID, outbound.PhoneSlotWindow+time.Second)
		}, slotFree},
		{"the call was not placed and nobody needs it", func(t *testing.T, s *Store, agID, ownerID string) {
			begun := placeCall(t, s, ownerID, callAccepted("CA1"))
			if _, err := s.AckAlertGroupAtomic(agID, actorNamed("nina"), nil, nil); err != nil {
				t.Fatal(err)
			}
			hear(t, s, callEvent(begun.AttemptID, "CA1", "failed", seqOf(4)))
		}, slotFree},
		{"the call was taken back", func(t *testing.T, s *Store, agID, ownerID string) {
			begun := placeCall(t, s, ownerID, callAccepted("CA1"))
			if _, err := s.AckAlertGroupAtomic(agID, actorNamed("nina"), nil, nil); err != nil {
				t.Fatal(err)
			}
			hear(t, s, callEvent(begun.AttemptID, "CA1", "canceled", seqOf(4)))
		}, slotFree},
		{"the outcome never came", func(t *testing.T, s *Store, _, ownerID string) {
			placeCall(t, s, ownerID, callAccepted("CA1"))
			exec(t, s, `UPDATE outbound_intents SET receipt_deadline = now() - interval '1 second'
				WHERE id = $1`, ownerID)
			if _, err := s.ReviewReceiptWait(ctx, ownerID); err != nil {
				t.Fatal(err)
			}
			if got := statusOf(t, s, ownerID); !got.Terminal() {
				t.Fatalf("the wait did not end: %s", got)
			}
		}, slotWindow},
		{"the answer was lost, then the deadline came", func(t *testing.T, s *Store, _, ownerID string) {
			placeCall(t, s, ownerID, concluded(outbound.OutcomeAmbiguous, "timeout"))
			exec(t, s, `UPDATE outbound_intents SET expires_at = now() - interval '1 second' WHERE id = $1`, ownerID)
			if _, err := s.ExpireDueIntents(ctx, outbound.FamilyNotification, 10); err != nil {
				t.Fatal(err)
			}
		}, slotWindow},
		{"the provider refused the request", func(t *testing.T, s *Store, agID, ownerID string) {
			placeCall(t, s, ownerID, concluded(outbound.OutcomeRetryableRejection, "rate_limited"))
			if _, err := s.AckAlertGroupAtomic(agID, actorNamed("nina"), nil, nil); err != nil {
				t.Fatal(err)
			}
		}, slotFree},
		{"the owner is gone", func(t *testing.T, s *Store, _, ownerID string) {
			placeCall(t, s, ownerID, callAccepted("CA1"))
			exec(t, s, `UPDATE call_slots SET owner_intent_id = 'long-gone'`)
		}, slotFree},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := setupTestDB(t)
			agID, ownerID := admitCallTo(t, s, "U0001")
			if tc.owner != nil {
				tc.owner(t, s, agID, ownerID)
			}
			_, askerID := admitCallTo(t, s, "U0001")
			if got := slotFor(t, s, askerID); got != tc.want {
				t.Fatalf("the slot says %s, want %s (owner is %s)", got, tc.want, statusOf(t, s, ownerID))
			}
			// The owner is never kept out by its own slot.
			if got := slotFor(t, s, ownerID); got != slotFree {
				t.Fatalf("the owner is told %s", got)
			}
		})
	}
}

// A call the claim reaches within the window ends as covered by the call
// before it: nothing is placed, the alert's history says why, and the next
// step of the escalation is not touched.
func TestACallWithinTheWindowIsCoalesced(t *testing.T) {
	s := setupTestDB(t)
	_, ownerID := admitCallTo(t, s, "U0001")
	begun := placeCall(t, s, ownerID, callAccepted("CA1"))

	agID, askerID := admitCallTo(t, s, "U0001")
	if leased := claimCalls(t, s); containsIntent(leased, askerID) {
		t.Fatal("a call was claimed while the person's phone was ringing")
	}

	hear(t, s, callEvent(begun.AttemptID, "CA1", "completed", seqOf(4)))
	token := claimCall(t, s, askerID)
	result := beginOne(t, s, askerID, token)
	if result.Outcome != outbound.BeginCoalesced {
		t.Fatalf("begin answered %s", result.Outcome)
	}
	if got := statusOf(t, s, askerID); got != outbound.StatusCoalesced {
		t.Fatalf("the covered call is %s", got)
	}
	if n := countOf(t, s, `SELECT count(*) FROM outbound_attempts
		WHERE intent_id = $1 AND record_kind = 'attempt'`, askerID); n != 0 {
		t.Fatal("a covered call opened an attempt")
	}
	if n := countOf(t, s, `SELECT count(*) FROM timeline_events
		WHERE alert_group_id = $1 AND message LIKE 'Not called again%'`, agID); n != 1 {
		t.Fatal("the alert's history does not say why nobody was called")
	}
	if n := countOf(t, s, `SELECT count(*) FROM call_reservations WHERE attempt_id IS NOT NULL`); n != 1 {
		t.Fatalf("%d reservations; the covered call spent the account's room", n)
	}
}

func claimCalls(t *testing.T, s *Store) []outbound.Leased {
	t.Helper()
	leased, err := s.ClaimDueIntents(context.Background(), outbound.ClaimRequest{
		Family: outbound.FamilyNotification, Provider: keys.ProviderPhone, Phase: outbound.ClaimRetriesFirst,
		Limit: 50, Lease: outbound.NotificationLease, WorkerID: "worker-1",
	})
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	return leased
}

func containsIntent(leased []outbound.Leased, id string) bool {
	for _, l := range leased {
		if l.Intent.ID == id {
			return true
		}
	}
	return false
}

// A call ends through many doors, and none of them knows about the slot. After
// each, the next call to the person is told free or window - never that the
// slot is still held.
func TestNoDoorLeavesTheSlotHeld(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, s *Store, agID, ownerID string)
		want string
	}{
		{"the machine: the call rang", func(t *testing.T, s *Store, _, ownerID string) {
			begun := placeCall(t, s, ownerID, callAccepted("CA1"))
			hear(t, s, callEvent(begun.AttemptID, "CA1", "busy", seqOf(4)))
		}, slotWindow},
		{"expiry of a repeat due after doubt", func(t *testing.T, s *Store, _, ownerID string) {
			placeCall(t, s, ownerID, concluded(outbound.OutcomeAmbiguous, "timeout"))
			exec(t, s, `UPDATE outbound_intents SET expires_at = now() - interval '1 second' WHERE id = $1`, ownerID)
			if _, err := s.ExpireDueIntents(ctx, outbound.FamilyNotification, 10); err != nil {
				t.Fatal(err)
			}
		}, slotWindow},
		{"an acknowledgement of a repeat due after a refusal", func(t *testing.T, s *Store, agID, ownerID string) {
			placeCall(t, s, ownerID, concluded(outbound.OutcomeRetryableRejection, "rate_limited"))
			if _, err := s.AckAlertGroupAtomic(agID, actorNamed("nina"), nil, nil); err != nil {
				t.Fatal(err)
			}
		}, slotFree},
		{"the escalation stopped by an earlier step", func(t *testing.T, s *Store, agID, ownerID string) {
			placeCall(t, s, ownerID, concluded(outbound.OutcomeAmbiguous, "timeout"))
			owner, err := s.GetIntent(ctx, ownerID)
			if err != nil {
				t.Fatal(err)
			}
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if err := lockAlertGroupTx(ctx, tx, agID); err != nil {
				t.Fatal(err)
			}
			if _, err := stopEscalationTx(ctx, tx, *owner, keys.Slot{Kind: keys.SlotPolicy, Index: -1}); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}, slotWindow},
		{"erasure of the person", func(t *testing.T, s *Store, _, ownerID string) {
			placeCall(t, s, ownerID, concluded(outbound.OutcomeAmbiguous, "timeout"))
			if err := erasure.NewService(s.ErasureRepository()).Erase(ctx, "bob"); err != nil {
				t.Fatal(err)
			}
		}, slotWindow},
		{"an operator's retry, then the acknowledgement", func(t *testing.T, s *Store, agID, ownerID string) {
			// An operator cannot end a call - expired is already the end -
			// but can bring one back, and the brought-back call holds the
			// slot like any repeat until something ends it.
			placeCall(t, s, ownerID, concluded(outbound.OutcomeAmbiguous, "timeout"))
			exec(t, s, `UPDATE outbound_intents SET expires_at = now() - interval '1 second' WHERE id = $1`, ownerID)
			if _, err := s.ExpireDueIntents(ctx, outbound.FamilyNotification, 10); err != nil {
				t.Fatal(err)
			}
			if got := resolve(t, s, outbound.ResolveAmbiguityRequest{
				IntentID: ownerID, Decision: outbound.DecisionRetryNewGeneration, Actor: byUser("u-nina"),
				Reason: "try once more", NewExpiresAt: ptrTime(time.Now().Add(time.Hour)), AcceptedDuplicateRisk: true,
			}); got.Outcome != outbound.ResolveResolved {
				t.Fatalf("the decision answered %+v", got)
			}
			if got := statusOf(t, s, ownerID); got.Terminal() {
				t.Fatalf("the retry left the call %s", got)
			}
			if _, err := s.AckAlertGroupAtomic(agID, actorNamed("nina"), nil, nil); err != nil {
				t.Fatal(err)
			}
		}, slotWindow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := setupTestDB(t)
			seedTeam(t, s, "devops", "alice", "bob")
			agID, ownerID := admitCallTo(t, s, "bob")
			_, askerID := admitCallTo(t, s, "bob")
			tc.end(t, s, agID, ownerID)
			if got := statusOf(t, s, ownerID); !got.Terminal() {
				t.Fatalf("the door left the owner %s", got)
			}
			if got := slotFor(t, s, askerID); got != tc.want {
				t.Fatalf("after the door the slot says %s, want %s", got, tc.want)
			}
			if tc.want == slotWindow {
				ageAttempts(t, s, ownerID, outbound.PhoneSlotWindow+time.Second)
				if got := slotFor(t, s, askerID); got != slotFree {
					t.Fatalf("after the window the slot says %s", got)
				}
			}
		})
	}
}

// Many alerts for one person, several workers: at most one call is placed,
// and every other call ends covered by it. No claim about which.
func TestAStormRingsAPersonOnce(t *testing.T) {
	s := setupTestDB(t)
	const alerts, workers = 20, 4
	ids := map[string]bool{}
	for i := 0; i < alerts; i++ {
		_, id := admitCallTo(t, s, "U0001")
		ids[id] = true
	}

	var mu sync.Mutex
	placed := map[string]string{} // intent -> attempt
	pass := func() {
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				for {
					leased, err := s.ClaimDueIntents(context.Background(), outbound.ClaimRequest{
						Family: outbound.FamilyNotification, Provider: keys.ProviderPhone,
						Phase: outbound.ClaimRetriesFirst, Limit: 3, Lease: outbound.NotificationLease,
						WorkerID: fmt.Sprintf("worker-%d", w),
					})
					if err != nil {
						t.Errorf("claim: %v", err)
						return
					}
					if len(leased) == 0 {
						return
					}
					for _, l := range leased {
						req := outbound.BeginAttemptRequest{
							IntentID: l.Intent.ID, LeaseToken: l.LeaseToken, WorkerID: fmt.Sprintf("worker-%d", w),
							Preparation: outbound.PreparationReady, BoundEndpoint: "+79161234567",
						}
						req.BoundContext, req.Capacity = callAccount(t, s, l.Intent.ID, outbound.BoundContext{})
						begun, err := s.BeginAttempt(context.Background(), req)
						if err != nil {
							t.Errorf("begin: %v", err)
							return
						}
						if begun.Outcome != outbound.BeginStarted {
							continue
						}
						mu.Lock()
						placed[l.Intent.ID] = begun.AttemptID
						mu.Unlock()
						if _, err := s.FinalizeDeliveryAttempt(context.Background(), outbound.FinalizeRequest{
							AttemptID: begun.AttemptID, LeaseToken: l.LeaseToken,
							Conclusion: callAccepted("CA-" + l.Intent.ID),
						}); err != nil {
							t.Errorf("finalize: %v", err)
							return
						}
					}
				}
			}(w)
		}
		wg.Wait()
	}

	pass()
	if len(placed) != 1 {
		t.Fatalf("%d calls were placed to one person", len(placed))
	}
	for id, attemptID := range placed {
		hear(t, s, callEvent(attemptID, "CA-"+id, "no-answer", seqOf(4)))
	}
	pass()
	if len(placed) != 1 {
		t.Fatalf("%d calls were placed to one person within the window", len(placed))
	}
	for id := range ids {
		if _, isOwner := placed[id]; isOwner {
			continue
		}
		if got := statusOf(t, s, id); got != outbound.StatusCoalesced {
			t.Errorf("a call that was not placed is %s, want coalesced", got)
		}
	}
}

// The account never has more calls alive than it allows, however many workers
// ask at once.
func TestAnAccountNeverCarriesMoreCallsThanItAllows(t *testing.T) {
	s := setupTestDB(t)
	const people, limit = 8, 2
	for i := 0; i < people; i++ {
		admitCallTo(t, s, fmt.Sprintf("U%04d", i+1))
	}
	capacity := &outbound.CallCapacity{AccountScope: testAccount.AccountScope, CPS: 1000, MaxConcurrent: limit}

	var mu sync.Mutex
	live, most, done := 0, 0, 0
	var wg sync.WaitGroup
	for w := 0; w < people; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
				leased, err := s.ClaimDueIntents(context.Background(), outbound.ClaimRequest{
					Family: outbound.FamilyNotification, Provider: keys.ProviderPhone,
					Phase: outbound.ClaimRetriesFirst, Limit: 1, Lease: outbound.NotificationLease,
					WorkerID: fmt.Sprintf("worker-%d", w),
				})
				if err != nil {
					t.Errorf("claim: %v", err)
					return
				}
				if len(leased) == 0 {
					mu.Lock()
					finished := done == people
					mu.Unlock()
					if finished {
						return
					}
					// Waiting for the account is seconds; the test does not
					// sleep through them.
					exec(t, s, `UPDATE outbound_intents SET next_attempt_at = now()
						WHERE id IN (SELECT id FROM outbound_intents WHERE status = 'pending'
						             FOR UPDATE SKIP LOCKED)`)
					continue
				}
				l := leased[0]
				begun, err := s.BeginAttempt(context.Background(), outbound.BeginAttemptRequest{
					IntentID: l.Intent.ID, LeaseToken: l.LeaseToken, WorkerID: fmt.Sprintf("worker-%d", w),
					Preparation: outbound.PreparationReady, BoundEndpoint: "+79161234567",
					BoundContext: testAccount, Capacity: capacity,
				})
				if err != nil {
					t.Errorf("begin: %v", err)
					return
				}
				if begun.Outcome != outbound.BeginStarted {
					continue
				}
				mu.Lock()
				live++
				most = max(most, live)
				mu.Unlock()
				time.Sleep(20 * time.Millisecond)
				if _, err := s.FinalizeDeliveryAttempt(context.Background(), outbound.FinalizeRequest{
					AttemptID: begun.AttemptID, LeaseToken: l.LeaseToken, Conclusion: callAccepted("CA-" + l.Intent.ID),
				}); err != nil {
					t.Errorf("finalize: %v", err)
					return
				}
				// Counted as over before the database knows: the count may
				// only ever be too low, never too high.
				mu.Lock()
				live--
				done++
				mu.Unlock()
				id, err := s.RecordProviderEvent(context.Background(),
					callEvent(begun.AttemptID, "CA-"+l.Intent.ID, "completed", seqOf(4)))
				if err == nil {
					_, err = s.ApplyProviderEvent(context.Background(), id, callTranslators)
				}
				if err != nil {
					t.Errorf("hear the end: %v", err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	if done != people {
		t.Fatalf("%d of %d calls were placed", done, people)
	}
	if most > limit {
		t.Fatalf("%d calls were alive at once on an account that allows %d", most, limit)
	}
}

// A full account is asked again in seconds, not at the end of the hold that
// filled it: the hold is given back when its call ends, which nothing
// announces.
func TestAFullAccountIsAskedAgainSoon(t *testing.T) {
	s := setupTestDB(t)
	capacity := &outbound.CallCapacity{AccountScope: testAccount.AccountScope, CPS: 1000, MaxConcurrent: 1}
	begin := func(intentID string) outbound.BeginAttemptResult {
		t.Helper()
		result, err := s.BeginAttempt(context.Background(), outbound.BeginAttemptRequest{
			IntentID: intentID, LeaseToken: claimCall(t, s, intentID), WorkerID: "worker-1",
			Preparation: outbound.PreparationReady, BoundEndpoint: "+79161234567",
			BoundContext: testAccount, Capacity: capacity,
		})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}

	_, first := admitCallTo(t, s, "U0001")
	begun := begin(first)
	finalize(t, s, begun.AttemptID, mustToken(t, s, first), callAccepted("CA1"))
	_, second := admitCallTo(t, s, "U0002")

	if got := begin(second); got.Outcome != outbound.BeginWaiting {
		t.Fatalf("a call on a full account answered %s", got.Outcome)
	}
	if due := dueIn(t, s, second); due > outbound.PhoneCapacityRecheck+time.Second {
		t.Fatalf("a call on a full account sleeps %s", due)
	}
	if n := countOf(t, s, `SELECT count(*) FROM outbound_attempts WHERE intent_id = $1`, second); n != 0 {
		t.Fatal("waiting for the account left a record")
	}

	hear(t, s, callEvent(begun.AttemptID, "CA1", "completed", seqOf(4)))
	exec(t, s, `UPDATE outbound_intents SET next_attempt_at = now() WHERE id = $1`, second)
	if got := begin(second); got.Outcome != outbound.BeginStarted {
		t.Fatalf("after the first call ended the second answered %s", got.Outcome)
	}
}

func ptrTime(at time.Time) *time.Time { return &at }

// A covered call takes the person's slot, then its alert's group, then itself
// - the group before the commitment, as an acknowledgement takes them. An
// acknowledgement that arrives while the covered call holds them waits, and
// both finish; taken the other way round, the two would deadlock.
func TestACoveredCallAndItsAcknowledgementDoNotDeadlock(t *testing.T) {
	s := setupTestDB(t)
	_, ownerID := admitCallTo(t, s, "U0001")
	begun := placeCall(t, s, ownerID, callAccepted("CA1"))
	hear(t, s, callEvent(begun.AttemptID, "CA1", "completed", seqOf(4)))
	agID, coveredID := admitCallTo(t, s, "U0001")
	token := claimCall(t, s, coveredID)

	acked := make(chan error, 1)
	afterCallIntentLock = func() {
		go func() {
			_, err := s.AckAlertGroupAtomic(agID, actorNamed("nina"), nil, nil)
			acked <- err
		}()
		// Long enough for the acknowledgement to take whatever it can.
		time.Sleep(300 * time.Millisecond)
	}
	defer func() { afterCallIntentLock = nil }()

	proposed, capacity := callAccount(t, s, coveredID, outbound.BoundContext{})
	result, err := s.BeginAttempt(context.Background(), outbound.BeginAttemptRequest{
		IntentID: coveredID, LeaseToken: token, WorkerID: "worker-1",
		Preparation: outbound.PreparationReady, BoundEndpoint: "+79161234567",
		BoundContext: proposed, Capacity: capacity,
	})
	if err != nil {
		t.Fatalf("the covered call: %v", err)
	}
	if result.Outcome != outbound.BeginCoalesced {
		t.Fatalf("the covered call answered %s", result.Outcome)
	}
	select {
	case err := <-acked:
		if err != nil {
			t.Fatalf("the acknowledgement: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the acknowledgement never finished")
	}
}

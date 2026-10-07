package store

import (
	"context"
	"testing"

	"github.com/tokayops/tokayops/internal/outbound"
	"github.com/tokayops/tokayops/internal/outbound/keys"
)

// Taking back a call nobody needs, through the store: every way the condition
// becomes true is found by the same read, with no door having to announce it.

func revocations(t *testing.T, s *Store) []outbound.EffectRef {
	t.Helper()
	due, err := s.ClaimDueRevocations(context.Background(), outbound.FamilyNotification,
		[]string{keys.ProviderPhone}, 10)
	if err != nil {
		t.Fatalf("claim the calls to take back: %v", err)
	}
	return due
}

func ack(t *testing.T, s *Store, agID string) {
	t.Helper()
	if _, err := s.AckAlertGroupAtomic(agID, actorNamed("nina"), nil, nil); err != nil {
		t.Fatalf("acknowledge %s: %v", agID, err)
	}
}

func TestACallNobodyNeedsIsTakenBack(t *testing.T) {
	t.Run("acknowledged while it rang", func(t *testing.T) {
		s := setupTestDB(t)
		agID, callID := admitCall(t, s)
		begun := placeCall(t, s, callID, callAccepted("CA1"))
		hear(t, s, callEvent(begun.AttemptID, "CA1", "ringing", seqOf(2)))
		if due := revocations(t, s); len(due) != 0 {
			t.Fatalf("a call somebody needs was offered to take back: %+v", due)
		}

		ack(t, s, agID)
		due := revocations(t, s)
		if len(due) != 1 || due[0].ExternalRef != "CA1" || due[0].ProviderStatus != "ringing" ||
			due[0].Context.AccountScope != testAccount.AccountScope {
			t.Fatalf("to take back: %+v", due)
		}
		if again := revocations(t, s); len(again) != 0 {
			t.Fatal("one call was offered twice before its next look")
		}

		if err := s.RecordRevocation(context.Background(), due[0]); err != nil {
			t.Fatal(err)
		}
		if n := countOf(t, s, `SELECT count(*) FROM outbound_intents
			WHERE id = $1 AND receipt_timeout_at <= now()`, callID); n != 1 {
			t.Fatal("the outcome of a taken-back call is not asked for at once")
		}
		if n := countOf(t, s, `SELECT count(*) FROM outbound_intent_events
			WHERE intent_id = $1 AND kind = 'revoke_requested'`, callID); n != 1 {
			t.Fatal("the journal does not say the call was taken back")
		}
		exec(t, s, `UPDATE outbound_effects SET revoke_next_at = now() - interval '1 second'`)
		if again := revocations(t, s); len(again) != 0 {
			t.Fatal("a call already taken back was offered again")
		}

		hear(t, s, callEvent(begun.AttemptID, "CA1", "canceled", seqOf(3)))
		if got := statusOf(t, s, callID); got != outbound.StatusCanceled {
			t.Fatalf("the taken-back call is %s", got)
		}
		_, nextID := admitCall(t, s)
		if got := slotFor(t, s, nextID); got != slotFree {
			t.Fatalf("after a call taken back the slot says %s", got)
		}
	})

	t.Run("acknowledged while the request was out", func(t *testing.T) {
		s := setupTestDB(t)
		agID, callID := admitCall(t, s)
		token := claimCall(t, s, callID)
		begun := beginOne(t, s, callID, token)
		ack(t, s, agID)
		if result := finalize(t, s, begun.AttemptID, token, callAccepted("CA1")); result.Row != "T16r" {
			t.Fatalf("accepted after the acknowledgement: %+v", result)
		}
		if due := revocations(t, s); len(due) != 1 || due[0].ExternalRef != "CA1" {
			t.Fatalf("to take back: %+v", due)
		}
	})

	for _, ending := range []struct {
		name string
		end  func(t *testing.T, s *Store, agID, intentID string)
	}{
		{"the call it covered was acknowledged", func(t *testing.T, s *Store, agID, _ string) {
			ack(t, s, agID)
		}},
		{"the call it covered expired", func(t *testing.T, s *Store, _, intentID string) {
			exec(t, s, `UPDATE outbound_intents SET expires_at = now() - interval '1 second' WHERE id = $1`, intentID)
			if _, err := s.ExpireDueIntents(context.Background(), outbound.FamilyNotification, 10); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(ending.name, func(t *testing.T) {
			s := setupTestDB(t)
			agA, callA := admitCallTo(t, s, "U0001")
			placeCall(t, s, callA, callAccepted("CA1"))
			agB, callB := admitCallTo(t, s, "U0001")

			ack(t, s, agA)
			if due := revocations(t, s); len(due) != 0 {
				t.Fatalf("a call still covering another was offered to take back: %+v", due)
			}
			ending.end(t, s, agB, callB)
			if got := statusOf(t, s, callB); !got.Terminal() {
				t.Fatalf("the covered call is %s", got)
			}
			if due := revocations(t, s); len(due) != 1 || due[0].ExternalRef != "CA1" {
				t.Fatalf("to take back once nothing is covered: %+v", due)
			}
		})
	}
}

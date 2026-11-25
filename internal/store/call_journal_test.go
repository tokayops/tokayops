package store

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/tokayops/tokayops/internal/outbound"
	"github.com/tokayops/tokayops/internal/outbound/keys"
)

// The alert's history names why a call had nobody to reach, and the three
// reasons are the only ones this sentence knows.
func TestANoContactLineNamesTheReason(t *testing.T) {
	for _, tc := range []struct {
		reason string
		want   string
	}{
		{keys.CallReasonNoNumber, "A notification had nobody to reach: no phone number"},
		{keys.CallReasonUnverified, "A notification had nobody to reach: the phone number is not verified"},
		{keys.CallReasonNotCovered, "A notification had nobody to reach: no phone provider covers the number"},
	} {
		got, _, ok := timelineLine(outbound.TimelineNoContact, tc.reason)
		if !ok || got != tc.want {
			t.Errorf("%s: %q, ok %v", tc.reason, got, ok)
		}
	}

	got, _, ok := timelineLine(outbound.TimelineNoContact, "carrier_pigeon")
	if !ok || got != "A notification had nobody to reach: no verified contact the provider can use" {
		t.Errorf("an unknown reason invented a cause: %q", got)
	}
	sent, _, ok := timelineLine(outbound.TimelineSent, keys.CallReasonNoNumber)
	if !ok || sent != "Notification sent" {
		t.Errorf("a reason changed a line that is not about contact: %q", sent)
	}
}

// The line the alert hears is that sentence, taken from the preparation's
// class in the same transaction. Not a second wording.
func TestTheAlertHearsWhyNobodyWasCalled(t *testing.T) {
	for _, reason := range []string{keys.CallReasonNoNumber, keys.CallReasonUnverified, keys.CallReasonNotCovered} {
		t.Run(reason, func(t *testing.T) {
			s := setupTestDB(t)
			agID, callID := admitCall(t, s)
			result, err := s.BeginAttempt(context.Background(), outbound.BeginAttemptRequest{
				IntentID: callID, LeaseToken: claimCall(t, s, callID), WorkerID: "worker-1",
				Preparation: outbound.PreparationNoContact, ErrorClass: reason, Summary: "nobody to call",
			})
			if err != nil || result.Outcome == outbound.BeginStarted {
				t.Fatalf("begin: %+v, %v", result, err)
			}
			want, _, ok := timelineLine(outbound.TimelineNoContact, reason)
			if !ok {
				t.Fatal("no wording")
			}
			var message string
			if err := s.db.QueryRow(`SELECT message FROM timeline_events
				WHERE alert_group_id = $1 AND message LIKE 'A notification had nobody to reach:%'`,
				agID).Scan(&message); err != nil {
				t.Fatal(err)
			}
			if message != want {
				t.Fatalf("the alert heard %q, want %q", message, want)
			}
		})
	}
}

// covered_by_intent_id is the owner at the moment the call was covered.
// Changing the slot's owner afterwards does not rewrite the old row.
func TestACoveredCallKeepsTheCallThatCoveredIt(t *testing.T) {
	s := setupTestDB(t)
	_, ownerID := admitCallTo(t, s, "U0001")
	begun := placeCall(t, s, ownerID, callAccepted("CA-owner"))
	agID, askerID := admitCallTo(t, s, "U0001")
	hear(t, s, callEvent(begun.AttemptID, "CA-owner", "completed", seqOf(4)))

	result := beginOne(t, s, askerID, claimCall(t, s, askerID))
	if result.Outcome != outbound.BeginCoalesced {
		t.Fatalf("begin answered %s", result.Outcome)
	}

	meta := timelineMeta(t, s, agID)
	if meta["covered_by_intent_id"] != ownerID || meta["intent_id"] != askerID {
		t.Fatalf("the row names %+v, want covered by %s beside %s", meta, ownerID, askerID)
	}

	exec(t, s, `UPDATE call_slots SET owner_intent_id = $1`, "someone-else")
	again := timelineMeta(t, s, agID)
	if again["covered_by_intent_id"] != ownerID || again["intent_id"] != askerID {
		t.Fatalf("after the slot moved on, the old row names %+v", again)
	}
}

func timelineMeta(t *testing.T, s *Store, groupID string) map[string]string {
	t.Helper()
	var raw string
	if err := s.db.QueryRow(`SELECT metadata FROM timeline_events
		WHERE alert_group_id = $1 AND message LIKE 'Not called again%'`, groupID).Scan(&raw); err != nil {
		t.Fatalf("read the coalesced line: %v", err)
	}
	var meta map[string]string
	if err := json.Unmarshal([]byte(raw), &meta); err != nil {
		t.Fatal(err)
	}
	return meta
}

// A request the provider accepted, and a call that then happened, stay two
// facts in the journal. A call the provider then withdrew is withdrawn.
func TestARequestedRevokeStaysARequestWhenTheCallHappens(t *testing.T) {
	t.Run("happened", func(t *testing.T) {
		s := setupTestDB(t)
		agID, callID := admitCall(t, s)
		begun := placeCall(t, s, callID, callAccepted("CA-happened"))
		hear(t, s, callEvent(begun.AttemptID, "CA-happened", "ringing", seqOf(2)))
		ack(t, s, agID)
		due := revocations(t, s)
		if len(due) != 1 {
			t.Fatalf("to take back: %+v", due)
		}
		if err := s.RecordRevocation(context.Background(), due[0]); err != nil {
			t.Fatal(err)
		}
		hear(t, s, callEvent(begun.AttemptID, "CA-happened", "completed", seqOf(4)))

		effect := oneEffect(t, s, callID)
		if effect.ExternalRef != "CA-happened" || effect.State != outbound.EffectHappened || effect.RevokeRequestedAt == nil {
			t.Fatalf("the journal says %+v", effect)
		}
	})

	t.Run("withdrawn", func(t *testing.T) {
		s := setupTestDB(t)
		agID, callID := admitCall(t, s)
		begun := placeCall(t, s, callID, callAccepted("CA-back"))
		hear(t, s, callEvent(begun.AttemptID, "CA-back", "ringing", seqOf(2)))
		ack(t, s, agID)
		due := revocations(t, s)
		if len(due) != 1 {
			t.Fatalf("to take back: %+v", due)
		}
		if err := s.RecordRevocation(context.Background(), due[0]); err != nil {
			t.Fatal(err)
		}
		hear(t, s, callEvent(begun.AttemptID, "CA-back", "canceled", seqOf(4)))

		effect := oneEffect(t, s, callID)
		if effect.ExternalRef != "CA-back" || effect.State != outbound.EffectWithdrawn || effect.RevokeRequestedAt == nil {
			t.Fatalf("the journal says %+v", effect)
		}
	})
}

func oneEffect(t *testing.T, s *Store, intentID string) outbound.EffectRecord {
	t.Helper()
	journal, err := s.IntentJournal(context.Background(), intentID)
	if err != nil || journal == nil {
		t.Fatalf("journal: %v", err)
	}
	if len(journal.Effects) != 1 {
		t.Fatalf("%d external calls", len(journal.Effects))
	}
	return journal.Effects[0]
}

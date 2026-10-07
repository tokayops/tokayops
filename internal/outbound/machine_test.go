package outbound

import (
	"errors"
	"strings"
	"testing"

	"github.com/tokayops/tokayops/internal/outbound/keys"
)

// The machine is checked twice over: a table of named rows that says what each
// rule does, and a walk of the whole input space that says nothing else does
// anything at all.
//
// The second half is the one that matters. A rule can be read; the absence of a
// rule cannot, and a state machine's real failures are the inputs nobody
// thought to write down - a cancellation arriving on a path that ignores it, an
// unknown outcome falling through to a default, a terminal state that turns out
// to have an exit.

var (
	allStatuses = []Status{
		StatusPending, StatusSending, StatusIdle, StatusManualReview, StatusAwaitingReceipt,
		StatusSucceeded, StatusPermanentFailed, StatusExpired, StatusCanceled, StatusNoContact,
		StatusCoalesced,
	}
	allVerdicts = Verdicts()
	allOutcomes = []Outcome{
		OutcomeAccepted, OutcomeRetryableRejection, OutcomePermanentRejection,
		OutcomeAmbiguous, OutcomeCanceled,
	}
	allPolicies = []AmbiguityPolicy{
		PolicyRetry, PolicyReconcileThenRetry, PolicyManualReview, PolicyAssumeAccepted,
	}
	allForms       = []Form{FormOneShot, FormEditable}
	allPreparation = []PreparationOutcome{
		PreparationReady, PreparationPermanent, PreparationTransient, PreparationNoContact,
		PreparationCoalesced,
	}
	allDecisions = []Decision{
		DecisionAssumeAccepted, DecisionCancel,
		DecisionRetryCurrentGeneration, DecisionRetryNewGeneration,
	}
	allAttemptKinds = []AttemptKind{AttemptCreate, AttemptMutation, AttemptReconcile}
	allCompletion   = []CompletionMode{CompletionOnAcceptance, CompletionOnProviderReceipt}
	bothWays        = []bool{false, true}
)

// receiptIntent is a call: one-shot, and its acceptance only means "queued".
func receiptIntent(status Status) Intent {
	i := sendingIntent()
	i.Provider = "phone"
	i.CompletionMode = CompletionOnProviderReceipt
	i.Status = status
	return i
}

func sendingIntent() Intent {
	return Intent{
		ID:              "intent-1",
		AlertGroupID:    "ag-1",
		KeyKind:         keys.KindEscalation,
		Provider:        "slack",
		Form:            FormOneShot,
		CompletionMode:  CompletionOnAcceptance,
		AmbiguityPolicy: PolicyRetry,
		Status:          StatusSending,
	}
}

// TestDecideNamedRows pins what each rule of the specification does. The row
// names are part of the assertion: a transition that lands in the right state
// by the wrong rule is a rule nobody is testing.
func TestDecideNamedRows(t *testing.T) {
	cases := []struct {
		name string
		in   Input
		to   Status
		row  string
	}{
		{
			name: "an attempt begins",
			in: Input{
				Intent:      Intent{Status: StatusPending},
				Trigger:     TriggerPreparation,
				Preparation: PreparationReady,
			},
			to: StatusSending, row: "T4",
		},
		{
			name: "preparation refused for good",
			in: Input{
				Intent:      Intent{Status: StatusPending},
				Trigger:     TriggerPreparation,
				Preparation: PreparationPermanent,
			},
			to: StatusPermanentFailed, row: "T4a",
		},
		{
			name: "preparation refused for now",
			in: Input{
				Intent:      Intent{Status: StatusPending},
				Trigger:     TriggerPreparation,
				Preparation: PreparationTransient,
			},
			to: StatusPending, row: "T4b",
		},
		{
			name: "accepted, one-shot",
			in: Input{
				Intent:  sendingIntent(),
				Trigger: TriggerFinishAttempt,
				Outcome: OutcomeAccepted,
			},
			to: StatusSucceeded, row: "T8/S1",
		},
		{
			name: "retryable",
			in: Input{
				Intent:  sendingIntent(),
				Trigger: TriggerFinishAttempt,
				Outcome: OutcomeRetryableRejection,
			},
			to: StatusPending, row: "T9",
		},
		{
			name: "permanently refused",
			in: Input{
				Intent:  sendingIntent(),
				Trigger: TriggerFinishAttempt,
				Outcome: OutcomePermanentRejection,
			},
			to: StatusPermanentFailed, row: "T10",
		},
		{
			name: "ambiguous, retry",
			in: Input{
				Intent:  sendingIntent(),
				Trigger: TriggerFinishAttempt,
				Outcome: OutcomeAmbiguous,
			},
			to: StatusPending, row: "T11",
		},
		{
			name: "ambiguous, reconcile first",
			in: func() Input {
				i := sendingIntent()
				i.AmbiguityPolicy = PolicyReconcileThenRetry
				return Input{Intent: i, Trigger: TriggerFinishAttempt, Outcome: OutcomeAmbiguous}
			}(),
			to: StatusPending, row: "T12",
		},
		{
			name: "ambiguous, ask a person",
			in: func() Input {
				i := sendingIntent()
				i.AmbiguityPolicy = PolicyManualReview
				return Input{Intent: i, Trigger: TriggerFinishAttempt, Outcome: OutcomeAmbiguous}
			}(),
			to: StatusManualReview, row: "T13",
		},
		{
			name: "ambiguous, assumed delivered",
			in: func() Input {
				i := sendingIntent()
				i.AmbiguityPolicy = PolicyAssumeAccepted
				return Input{Intent: i, Trigger: TriggerFinishAttempt, Outcome: OutcomeAmbiguous}
			}(),
			to: StatusSucceeded, row: "T14/S1",
		},
		{
			name: "withdrawn while failing",
			in: func() Input {
				i := sendingIntent()
				i.CancellationRequested = true
				return Input{Intent: i, Trigger: TriggerFinishAttempt, Outcome: OutcomeRetryableRejection}
			}(),
			to: StatusCanceled, row: "T15",
		},
		{
			name: "withdrawn, but it had already gone out",
			in: func() Input {
				i := sendingIntent()
				i.CancellationRequested = true
				return Input{Intent: i, Trigger: TriggerFinishAttempt, Outcome: OutcomeAccepted}
			}(),
			to: StatusSucceeded, row: "T16/S1",
		},
		{
			name: "an editable card applied the latest revision",
			in: func() Input {
				i := sendingIntent()
				i.Form = FormEditable
				i.DesiredRevision = 3
				return Input{
					Intent: i, Trigger: TriggerFinishAttempt,
					Outcome: OutcomeAccepted, AttemptRevision: revisionOf(3),
				}
			}(),
			to: StatusIdle, row: "T8/S3",
		},
		{
			name: "an editable card fell behind while it was sending",
			in: func() Input {
				i := sendingIntent()
				i.Form = FormEditable
				i.DesiredRevision = 4
				return Input{
					Intent: i, Trigger: TriggerFinishAttempt,
					Outcome: OutcomeAccepted, AttemptRevision: revisionOf(3),
				}
			}(),
			to: StatusPending, row: "T8/S4",
		},
		{
			name: "an editable card applied its last revision",
			in: func() Input {
				i := sendingIntent()
				i.Form = FormEditable
				i.DesiredRevision = 3
				return Input{
					Intent: i, Trigger: TriggerFinishAttempt, Outcome: OutcomeAccepted,
					AttemptRevision: revisionOf(3), AttemptIsFinal: true,
				}
			}(),
			to: StatusSucceeded, row: "T8/S2",
		},
		{
			// A handover announcement: one message, drawn from its own payload,
			// with no revision to report and none to compare against.
			name: "an announcement settled with no revision at all",
			in: func() Input {
				i := sendingIntent()
				i.Form = FormOneShot
				return Input{
					Intent: i, Trigger: TriggerFinishAttempt, Outcome: OutcomeAccepted,
				}
			}(),
			to: StatusSucceeded, row: "T8/S1",
		},
		{
			name: "a lease died mid-flight",
			in:   Input{Intent: sendingIntent(), Trigger: TriggerRecoverStale},
			to:   StatusPending, row: "T7",
		},
		{
			name: "a lease died mid-flight, past the deadline",
			in:   Input{Intent: sendingIntent(), Trigger: TriggerRecoverStale, Expired: true},
			to:   StatusExpired, row: "T7",
		},
		{
			name: "an operator accepts the risk",
			in: func() Input {
				i := sendingIntent()
				i.Status = StatusManualReview
				return Input{Intent: i, Trigger: TriggerOperator, Decision: DecisionAssumeAccepted}
			}(),
			to: StatusSucceeded, row: "T25/S1",
		},
		{
			name: "an operator gives up on it",
			in: func() Input {
				i := sendingIntent()
				i.Status = StatusManualReview
				return Input{Intent: i, Trigger: TriggerOperator, Decision: DecisionCancel}
			}(),
			to: StatusCanceled, row: "T27",
		},
		{
			name: "an operator decides not to deliver a confirmed failure",
			in: func() Input {
				i := sendingIntent()
				i.Status = StatusPermanentFailed
				return Input{Intent: i, Trigger: TriggerOperator, Decision: DecisionCancel}
			}(),
			to: StatusCanceled, row: "T30",
		},
		{
			name: "an operator fixed the configuration",
			in: func() Input {
				i := sendingIntent()
				i.Status = StatusPermanentFailed
				return Input{Intent: i, Trigger: TriggerOperator, Decision: DecisionRetryCurrentGeneration}
			}(),
			to: StatusPending, row: "T31",
		},
		{
			name: "an operator starts a new effect",
			in: func() Input {
				i := sendingIntent()
				i.Status = StatusManualReview
				return Input{
					Intent: i, Trigger: TriggerOperator,
					Decision: DecisionRetryNewGeneration, LastAttemptKind: AttemptCreate,
				}
			}(),
			to: StatusPending, row: "T29",
		},
		{
			name: "an operator revives an expired commitment",
			in: func() Input {
				i := sendingIntent()
				i.Status = StatusExpired
				return Input{
					Intent: i, Trigger: TriggerOperator,
					Decision: DecisionRetryCurrentGeneration, NewExpiryProvided: true,
				}
			}(),
			to: StatusPending, row: "T33",
		},
		{
			name: "a call accepted into the provider's queue waits for its fate",
			in: Input{
				Intent: receiptIntent(StatusSending), Trigger: TriggerFinishAttempt, Outcome: OutcomeAccepted,
			},
			to: StatusAwaitingReceipt, row: "T8r",
		},
		{
			name: "a provider refused a call, and the generation is settled",
			in: Input{
				Intent: receiptIntent(StatusSending), Trigger: TriggerFinishAttempt,
				Outcome: OutcomePermanentRejection,
			},
			to: StatusPending, row: "T10r",
		},
		{
			name: "a provider refused a repeat while the first call may be ringing",
			in: Input{
				Intent: receiptIntent(StatusSending), Trigger: TriggerFinishAttempt,
				Outcome: OutcomePermanentRejection, DoubtInGeneration: true,
			},
			to: StatusAwaitingReceipt, row: "T10w",
		},
		{
			name: "nobody to reach through the provider",
			in: Input{
				Intent:      Intent{Status: StatusPending},
				Trigger:     TriggerPreparation,
				Preparation: PreparationNoContact,
			},
			to: StatusNoContact, row: "T4c",
		},
		{
			name: "the person was called a moment ago",
			in: Input{
				Intent:      Intent{Status: StatusPending},
				Trigger:     TriggerPreparation,
				Preparation: PreparationCoalesced,
			},
			to: StatusCoalesced, row: "T4s",
		},
		{
			name: "a call accepted while the alert was being acknowledged still waits",
			in: func() Input {
				i := receiptIntent(StatusSending)
				i.CancellationRequested = true
				return Input{Intent: i, Trigger: TriggerFinishAttempt, Outcome: OutcomeAccepted}
			}(),
			to: StatusAwaitingReceipt, row: "T16r",
		},
		{
			name: "the provider says the call took place",
			in: Input{
				Intent: receiptIntent(StatusAwaitingReceipt), Trigger: TriggerVerdict, Verdict: VerdictHappened,
			},
			to: StatusSucceeded, row: "T35/S1",
		},
		{
			name: "a doubtful call due to be repeated turns out to have taken place",
			in: Input{
				Intent: receiptIntent(StatusPending), Trigger: TriggerVerdict, Verdict: VerdictHappened,
			},
			to: StatusSucceeded, row: "T35p",
		},
		{
			name: "the provider could not place the call",
			in: Input{
				Intent: receiptIntent(StatusAwaitingReceipt), Trigger: TriggerVerdict, Verdict: VerdictNotPlaced,
			},
			to: StatusPending, row: "T36",
		},
		{
			name: "a call nobody needs any more was not placed",
			in: func() Input {
				i := receiptIntent(StatusAwaitingReceipt)
				i.ObligationWithdrawn = true
				return Input{Intent: i, Trigger: TriggerVerdict, Verdict: VerdictNotPlaced}
			}(),
			to: StatusCanceled, row: "T36w",
		},
		{
			name: "the wait ended with nothing heard",
			in: Input{
				Intent: receiptIntent(StatusAwaitingReceipt), Trigger: TriggerVerdict, Verdict: VerdictUnknown,
			},
			to: StatusSucceeded, row: "T37/S1",
		},
		{
			name: "the call is still going",
			in: Input{
				Intent: receiptIntent(StatusAwaitingReceipt), Trigger: TriggerVerdict, Verdict: VerdictStillGoing,
			},
			to: StatusAwaitingReceipt, row: "T38",
		},
		{
			name: "a doubtful call due to be repeated is known to be ringing",
			in: Input{
				Intent: receiptIntent(StatusPending), Trigger: TriggerVerdict, Verdict: VerdictStillGoing,
			},
			to: StatusAwaitingReceipt, row: "T39",
		},
		{
			name: "a doubtful call due to be repeated was definitely not placed",
			in: Input{
				Intent: receiptIntent(StatusPending), Trigger: TriggerVerdict, Verdict: VerdictNotPlaced,
			},
			to: StatusPending, row: "T36p",
		},
		{
			name: "an earlier call took place while this request was open",
			in: Input{
				Intent: receiptIntent(StatusSending), Trigger: TriggerVerdict, Verdict: VerdictHappened,
			},
			to: StatusSucceeded, row: "T35s",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Decide(tc.in)
			if err != nil {
				t.Fatalf("the machine refused a rule it has: %v", err)
			}
			if got.To != tc.to {
				t.Errorf("landed in %s, want %s", got.To, tc.to)
			}
			if got.Row != tc.row {
				t.Errorf("fired rule %s, want %s", got.Row, tc.row)
			}
		})
	}
}

// TestDecideRefusesWhatItDoesNotHave pins the refusals that are decisions
// rather than gaps: each of these is something a caller might reasonably ask
// for and the domain deliberately will not do.
func TestDecideRefusesWhatItDoesNotHave(t *testing.T) {
	manualReview := func() Intent {
		i := sendingIntent()
		i.Status = StatusManualReview
		return i
	}

	cases := []struct {
		name string
		in   Input
	}{
		{
			name: "assuming delivery of a confirmed refusal",
			in: func() Input {
				i := sendingIntent()
				i.Status = StatusPermanentFailed
				return Input{Intent: i, Trigger: TriggerOperator, Decision: DecisionAssumeAccepted}
			}(),
		},
		{
			name: "assuming delivery of something that expired unsent",
			in: func() Input {
				i := sendingIntent()
				i.Status = StatusExpired
				return Input{Intent: i, Trigger: TriggerOperator, Decision: DecisionAssumeAccepted}
			}(),
		},
		{
			name: "assuming delivery of an editable card with nothing to edit",
			in: func() Input {
				i := manualReview()
				i.Form = FormEditable
				return Input{Intent: i, Trigger: TriggerOperator, Decision: DecisionAssumeAccepted}
			}(),
		},
		{
			name: "cancelling something that already expired",
			in: func() Input {
				i := sendingIntent()
				i.Status = StatusExpired
				return Input{Intent: i, Trigger: TriggerOperator, Decision: DecisionCancel}
			}(),
		},
		{
			name: "reviving an expired commitment with no new deadline",
			in: func() Input {
				i := sendingIntent()
				i.Status = StatusExpired
				return Input{Intent: i, Trigger: TriggerOperator, Decision: DecisionRetryCurrentGeneration}
			}(),
		},
		{
			name: "a new effect where the old one may still exist",
			in: Input{
				Intent: manualReview(), Trigger: TriggerOperator,
				Decision: DecisionRetryNewGeneration, LastAttemptKind: AttemptMutation,
			},
		},
		{
			name: "a new effect after doubt, with nobody accepting the duplicate",
			in: Input{
				Intent: manualReview(), Trigger: TriggerOperator,
				Decision: DecisionRetryNewGeneration, LastAttemptKind: AttemptCreate,
				AmbiguousInGeneration: true,
			},
		},
		{
			name: "assuming delivery automatically for an editable card",
			in: func() Input {
				i := sendingIntent()
				i.Form = FormEditable
				i.AmbiguityPolicy = PolicyAssumeAccepted
				return Input{Intent: i, Trigger: TriggerFinishAttempt, Outcome: OutcomeAmbiguous}
			}(),
		},
		{
			// A change to a message whose existence is still unconfirmed has
			// nothing to be aimed at.
			name: "an editable card that waits for the provider's own confirmation",
			in: func() Input {
				i := sendingIntent()
				i.CompletionMode = CompletionOnProviderReceipt
				i.Form = FormEditable
				i.DesiredRevision = 3
				return Input{Intent: i, Trigger: TriggerFinishAttempt, Outcome: OutcomeAccepted,
					AttemptRevision: revisionOf(3)}
			}(),
		},
		{
			name: "a verdict for a commitment that does not wait for one",
			in: func() Input {
				i := sendingIntent()
				i.Status = StatusPending
				return Input{Intent: i, Trigger: TriggerVerdict, Verdict: VerdictHappened}
			}(),
		},
		{
			// The wait belongs to an accepted call; a call due to be repeated
			// has none to be over.
			name: "the end of a wait for a call due to be repeated",
			in: func() Input {
				i := receiptIntent(StatusPending)
				return Input{Intent: i, Trigger: TriggerVerdict, Verdict: VerdictUnknown}
			}(),
		},
		{
			name: "a request still open, and nothing known to have happened",
			in: func() Input {
				i := receiptIntent(StatusSending)
				return Input{Intent: i, Trigger: TriggerVerdict, Verdict: VerdictNotPlaced}
			}(),
		},
		{
			name: "an attempt closed as cancelled that nobody withdrew",
			in: Input{
				Intent: sendingIntent(), Trigger: TriggerFinishAttempt, Outcome: OutcomeCanceled,
			},
		},
		{
			name: "finishing an attempt that was never started",
			in: Input{
				Intent: Intent{Status: StatusPending}, Trigger: TriggerFinishAttempt,
				Outcome: OutcomeAccepted,
			},
		},
		{
			name: "an operator decision on something still in flight",
			in: Input{
				Intent: sendingIntent(), Trigger: TriggerOperator, Decision: DecisionCancel,
			},
		},
		{
			// An editable card is drawn from a state that HAS revisions, so an
			// attempt on one that applied none is a contradiction. Answered as
			// "revision 0" it would be behind every desired revision and go
			// back in the queue forever.
			name: "an editable card that applied no revision",
			in: func() Input {
				i := sendingIntent()
				i.Form = FormEditable
				i.DesiredRevision = 3
				return Input{Intent: i, Trigger: TriggerFinishAttempt, Outcome: OutcomeAccepted}
			}(),
		},
		{
			// The same contradiction wearing the one flag that used to get past
			// it: "final" is a statement about a revision, so an attempt that
			// applied none cannot have applied the last one.
			name: "an editable card that applied no revision, and called it the last",
			in: func() Input {
				i := sendingIntent()
				i.Form = FormEditable
				i.DesiredRevision = 3
				return Input{
					Intent: i, Trigger: TriggerFinishAttempt, Outcome: OutcomeAccepted,
					AttemptIsFinal: true,
				}
			}(),
		},
		{
			name: "a trigger nobody defined",
			in:   Input{Intent: sendingIntent(), Trigger: Trigger("apply_provider_event")},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Decide(tc.in)
			if err == nil {
				t.Fatal("the machine performed a transition it does not have")
			}
			if !errors.Is(err, ErrInvalidTransition) {
				t.Fatalf("expected an invalid transition, got: %v", err)
			}
		})
	}
}

// TestDecideOverTheWholeInputSpace walks every combination the machine can be
// asked about and checks the properties that have to hold for all of them.
//
// This is where "exhaustive" stops being a claim. Each case either produces one
// named transition or refuses; nothing falls through, nothing depends on the
// order two guards happen to be written in, and no terminal state is left by
// anything but a person.
func TestDecideOverTheWholeInputSpace(t *testing.T) {
	checked := 0

	check := func(in Input) {
		checked++

		got, err := Decide(in)
		if err != nil {
			if !errors.Is(err, ErrInvalidTransition) {
				t.Fatalf("a refusal that is not a contract violation: %v", err)
			}
			return
		}

		// Determinism: the same question twice is the same answer. A machine
		// that reads anything but its input would fail here.
		again, againErr := Decide(in)
		if againErr != nil || again != got {
			t.Fatalf("asked twice, answered differently:\nfirst: %+v\nthen:  %+v (%v)",
				got, again, againErr)
		}

		if got.Row == "" {
			t.Fatalf("a transition with no rule behind it: %+v", in)
		}
		if !knownStatus(got.To) {
			t.Fatalf("landed outside the domain, in %q", got.To)
		}

		e := got.Effects

		// An effect is opened exactly when the commitment has none. Opening a
		// second one would ask the provider to create a second object, at a
		// second address, under a second key - and nobody could say afterwards
		// which of them the recipient saw.
		if e.OpenGeneration && in.Intent.GenerationBound {
			t.Fatalf("a bound effect was opened again: %+v", in)
		}
		if got.To == StatusSending && !e.OpenGeneration && !in.Intent.GenerationBound {
			t.Fatalf("a call was authorised with no address bound to send to: %+v", in)
		}

		// A commitment nobody is allowed to leave was left.
		if in.Intent.Status.Terminal() && in.Trigger != TriggerOperator {
			t.Fatalf("%s was left by %s", in.Intent.Status, in.Trigger)
		}

		// Success is one shape, whatever proved it.
		if e.Proof != "" {
			if !e.ApplyRevision || !e.StoreReceipt || !e.TriggerGroup || !e.ResetFailureStreak {
				t.Fatalf("a success that did not settle: %+v", e)
			}
			switch got.To {
			case StatusSucceeded, StatusIdle, StatusPending:
			default:
				t.Fatalf("a success landed in %s", got.To)
			}
			if e.Proof == ProofAssumed && !e.RecordDuplicateRisk {
				t.Fatal("an assumed success recorded no risk")
			}
		} else if e.ApplyRevision || e.TriggerGroup {
			t.Fatalf("a non-success applied a revision or moved the group: %+v", e)
		} else if e.StoreReceipt && got.To != StatusAwaitingReceipt {
			// The one non-success that keeps coordinates: the call exists at
			// the provider, and its fate is what the wait is for.
			t.Fatalf("a non-success stored a receipt and did not wait: %+v", got)
		}

		// Waiting is one shape: a one-shot call whose acceptance only means
		// "queued", holding nothing, with its wait scheduled.
		if got.To == StatusAwaitingReceipt {
			if in.Intent.CompletionMode != CompletionOnProviderReceipt || in.Intent.Form != FormOneShot {
				t.Fatalf("a commitment that does not wait was put to waiting: %+v", in)
			}
			if !e.AwaitReceipt {
				t.Fatalf("waiting with no wait scheduled: %+v", got)
			}
			if in.Intent.Status != StatusAwaitingReceipt && !e.ClearLease {
				t.Fatalf("started waiting holding a lease: %+v", got)
			}
		}
		if e.AwaitReceipt && got.To != StatusAwaitingReceipt {
			t.Fatalf("scheduled a wait for a commitment in %s", got.To)
		}

		// A call nobody needs any more is not made again.
		if (in.Intent.ObligationWithdrawn || e.WithdrawObligation) &&
			(e.NewGeneration || e.ScheduleNow || e.ScheduleRetry) {
			t.Fatalf("a withdrawn obligation scheduled another call: %+v", got)
		}
		if e.WithdrawObligation && !in.Intent.CancellationRequested {
			t.Fatal("recorded a withdrawal nobody asked for")
		}

		// Leaving "sending" always releases what was held there. A lease or an
		// attempt id left behind is a row nothing will ever pick up again.
		if in.Intent.Status == StatusSending && got.To != StatusSending {
			if !e.ClearLease || !e.ClearCurrentAttempt {
				t.Fatalf("left sending without releasing the lease or the attempt: %+v", e)
			}
		}

		// The withdrawal flag is consumed exactly where it was read.
		if e.ConsumeCancellation && !in.Intent.CancellationRequested {
			t.Fatal("consumed a withdrawal nobody asked for")
		}
		if in.Intent.CancellationRequested && in.Intent.Status == StatusSending &&
			in.Trigger != TriggerOperator && !e.ConsumeCancellation {
			t.Fatalf("left a withdrawal unconsumed: %+v", got)
		}

		// Two schedules are one schedule too many.
		if e.ScheduleRetry && e.ScheduleNow {
			t.Fatalf("scheduled the next attempt twice: %+v", e)
		}
		if (e.ScheduleRetry || e.ScheduleNow) && got.To != StatusPending {
			t.Fatalf("scheduled an attempt for a commitment in %s", got.To)
		}
		if e.BumpFailureStreak && e.ResetFailureStreak {
			t.Fatalf("both raised and cleared the failure streak: %+v", e)
		}

		// Doubt is never resolved by silence: an ambiguous attempt always ends
		// somewhere a person or a retry can reach.
		if in.Trigger == TriggerFinishAttempt && in.Outcome == OutcomeAmbiguous &&
			!in.Intent.CancellationRequested {
			switch got.To {
			case StatusPending, StatusManualReview, StatusSucceeded, StatusIdle:
			default:
				t.Fatalf("an ambiguous attempt was buried in %s", got.To)
			}
		}
	}

	for _, status := range allStatuses {
		for _, prep := range allPreparation {
			for _, bound := range bothWays {
				check(Input{
					Intent:      Intent{Status: status, GenerationBound: bound},
					Trigger:     TriggerPreparation,
					Preparation: prep,
				})
			}
		}
	}

	for _, status := range allStatuses {
		for _, outcome := range allOutcomes {
			for _, policy := range allPolicies {
				for _, form := range allForms {
					for _, completion := range allCompletion {
						for _, final := range bothWays {
							for _, canceled := range bothWays {
								// Three answers, not two: an attempt can have
								// applied the revision that was wanted, one
								// that has since been overtaken, or none at all
								// - which is every commitment drawn from its
								// own payload.
								for _, revision := range []*int64{nil, revisionOf(2), revisionOf(3)} {
									for _, doubt := range bothWays {
										intent := sendingIntent()
										intent.Status = status
										intent.AmbiguityPolicy = policy
										intent.Form = form
										intent.CompletionMode = completion
										intent.CancellationRequested = canceled
										intent.DesiredRevision = 3
										check(Input{
											Intent:            intent,
											Trigger:           TriggerFinishAttempt,
											Outcome:           outcome,
											AttemptRevision:   revision,
											AttemptIsFinal:    final,
											DoubtInGeneration: doubt,
										})
									}
								}
							}
						}
					}
				}
			}
		}
	}

	for _, status := range allStatuses {
		for _, policy := range allPolicies {
			for _, form := range allForms {
				for _, canceled := range bothWays {
					for _, expired := range bothWays {
						intent := sendingIntent()
						intent.Status = status
						intent.AmbiguityPolicy = policy
						intent.Form = form
						intent.CancellationRequested = canceled
						check(Input{
							Intent:  intent,
							Trigger: TriggerRecoverStale,
							Expired: expired,
						})
					}
				}
			}
		}
	}

	for _, status := range allStatuses {
		for _, decision := range allDecisions {
			for _, form := range allForms {
				for _, receipt := range bothWays {
					for _, kind := range allAttemptKinds {
						for _, ambiguous := range bothWays {
							for _, risk := range bothWays {
								for _, loss := range bothWays {
									for _, expiry := range bothWays {
										intent := sendingIntent()
										intent.Status = status
										intent.Form = form
										intent.HasReceipt = receipt
										check(Input{
											Intent:                intent,
											Trigger:               TriggerOperator,
											Decision:              decision,
											LastAttemptKind:       kind,
											AmbiguousInGeneration: ambiguous,
											AcceptedDuplicateRisk: risk,
											ResourceLossConfirmed: loss,
											NewExpiryProvided:     expiry,
										})
									}
								}
							}
						}
					}
				}
			}
		}
	}

	for _, status := range allStatuses {
		for _, verdict := range allVerdicts {
			for _, form := range allForms {
				for _, completion := range allCompletion {
					for _, withdrawn := range bothWays {
						for _, receipt := range bothWays {
							intent := sendingIntent()
							intent.Status = status
							intent.Form = form
							intent.CompletionMode = completion
							intent.ObligationWithdrawn = withdrawn
							intent.HasReceipt = receipt
							intent.DesiredRevision = 3
							check(Input{Intent: intent, Trigger: TriggerVerdict, Verdict: verdict})
						}
					}
				}
			}
		}
	}

	if checked < 1000 {
		t.Fatalf("the walk covered only %d inputs; it is meant to be exhaustive", checked)
	}
	t.Logf("walked %d inputs", checked)
}

func knownStatus(s Status) bool {
	for _, known := range allStatuses {
		if known == s {
			return true
		}
	}
	return false
}

// revisionOf is the revision an attempt applied, as the machine takes it: a
// pointer, so "applied none" and "applied revision zero" stay apart.
func revisionOf(value int64) *int64 { return &value }

// TestAWebhookCommitmentHasOneDoorToANewEffect. An operator's retry, of either
// generation, is refused for the webhook kinds from every state it is allowed
// for an escalation - and refused for THAT reason, before anything about
// deadlines or duplicate risk, so the operator is told the real one. Cancel is
// untouched: it starts nothing.
func TestAWebhookCommitmentHasOneDoorToANewEffect(t *testing.T) {
	for _, kind := range []keys.Kind{keys.KindWebhookEvent, keys.KindWebhookReplay} {
		for _, status := range []Status{StatusManualReview, StatusPermanentFailed, StatusExpired} {
			for _, decision := range []Decision{DecisionRetryNewGeneration, DecisionRetryCurrentGeneration} {
				i := sendingIntent()
				i.KeyKind = kind
				i.Status = status
				// Every other guard satisfied, so the refusal can only be the door.
				in := Input{Intent: i, Trigger: TriggerOperator, Decision: decision,
					LastAttemptKind: AttemptCreate, NewExpiryProvided: true}
				_, err := Decide(in)
				if !errors.Is(err, ErrInvalidTransition) {
					t.Fatalf("%s %s %s: %v", kind, status, decision, err)
				}
				if !strings.Contains(err.Error(), "replay") {
					t.Fatalf("%s %s %s refused for the wrong reason: %v", kind, status, decision, err)
				}
			}
		}

		// The same input for an escalation goes through: the door is the kind's.
		i := sendingIntent()
		i.Status = StatusPermanentFailed
		if _, err := Decide(Input{Intent: i, Trigger: TriggerOperator,
			Decision: DecisionRetryNewGeneration, LastAttemptKind: AttemptCreate}); err != nil {
			t.Fatalf("an escalation's operator retry was refused: %v", err)
		}

		// Cancel is not a new effect and stays open to the webhook kinds.
		w := sendingIntent()
		w.KeyKind = kind
		w.Status = StatusPermanentFailed
		got, err := Decide(Input{Intent: w, Trigger: TriggerOperator, Decision: DecisionCancel})
		if err != nil || got.To != StatusCanceled || got.Row != "T30" {
			t.Fatalf("cancel on a webhook commitment: %+v %v", got, err)
		}
	}

	// A kind nobody knows is refused too, not waved through.
	u := sendingIntent()
	u.KeyKind = keys.Kind("something_newer")
	u.Status = StatusPermanentFailed
	if _, err := Decide(Input{Intent: u, Trigger: TriggerOperator,
		Decision: DecisionRetryNewGeneration, LastAttemptKind: AttemptCreate}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("an unknown kind was retried: %v", err)
	}
}

// TestASatelliteWritesNoHistory. The alert's history says when the card went
// out and whether it failed; the messages under the card are not events of
// the alert. Whatever a satellite does, the transition is the card's and the
// effects on the group are none: no line, and no group moved by a thread.
func TestASatelliteWritesNoHistory(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   Input
	}{
		{name: "accepted", in: Input{Intent: sendingIntent(), Trigger: TriggerFinishAttempt, Outcome: OutcomeAccepted}},
		{name: "refused for good", in: Input{Intent: sendingIntent(), Trigger: TriggerFinishAttempt,
			Outcome: OutcomePermanentRejection}},
		{name: "refused before the network", in: Input{Intent: Intent{Status: StatusPending},
			Trigger: TriggerPreparation, Preparation: PreparationPermanent}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asCard, err := Decide(tc.in)
			if err != nil {
				t.Fatalf("the card: %v", err)
			}
			if asCard.Effects.Timeline == TimelineNone {
				t.Fatalf("the card's %s writes no history, so this case proves nothing", tc.name)
			}

			satellite := tc.in
			satellite.Intent.TargetKind = keys.TargetThread
			satellite.Intent.ParentID = "card-1"
			asThread, err := Decide(satellite)
			if err != nil {
				t.Fatalf("the thread: %v", err)
			}
			if asThread.To != asCard.To {
				t.Fatalf("the thread goes to %s and the card to %s", asThread.To, asCard.To)
			}
			if asThread.Effects.Timeline != TimelineNone {
				t.Fatalf("the thread writes %q into the alert's history", asThread.Effects.Timeline)
			}
			if asThread.Effects.TriggerGroup {
				t.Fatal("the thread moves the group")
			}
		})
	}
}

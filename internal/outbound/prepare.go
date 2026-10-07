package outbound

import "context"

// Preparation is what a worker resolves before it asks to make a call: the
// address, the credentials, the configuration - everything that can fail
// without touching the provider.
//
// It happens outside the transaction and outside the domain, because the
// transaction that opens an attempt must not be waiting on anything but the
// database. What reaches the domain is the ANSWER.
//
// The fields are closed and the constructors below are the only way in. Held
// open they were an invitation to the two states this has no word for: ready
// with nowhere to send, and refused with no reason - the first sends a message
// into the void, the second leaves a journal entry that explains nothing.
type Preparation struct {
	outcome    PreparationOutcome
	endpoint   string
	context    BoundContext
	capacity   *CallCapacity
	errorClass string
	summary    string
}

// Preparer answers whether a call may be made, for one provider.
//
// It returns no error, and that is the contract rather than an omission: every
// way this can fail is one of the three outcomes. An infrastructure hiccup is
// transient, a missing integration or an unlinked identity is permanent, and a
// preparer that returned an error as well would be inventing a fourth state the
// journal has no word for.
type Preparer interface {
	Prepare(ctx context.Context, intent Intent) Preparation
}

// ParentEndedWithoutMessage is the refusal of a satellite whose card ended
// without ever making a message: there is no thread to write under. Stated by
// the domain rather than by a channel, before the channel is asked, and only
// recorded once the store has checked the card again under its lock - a
// person may have brought the card back in the meantime.
const ParentEndedWithoutMessage = "parent_ended_without_message"

// Ready is the preparation of a call that may go ahead.
//
// An empty address is NOT turned into a refusal here, and the difference
// matters. "This recipient has no address" is a fact about the world and a
// preparer says it with Impossible("identity_not_linked", ...), which ends the
// commitment. "Ready, and I forgot the address" is a bug in the adapter, and
// the store refuses it as a contract violation that changes nothing - so the
// work waits for a build that resolves addresses properly instead of being
// ended by one that does not.
//
// The same mistake had two different fates depending on which layer noticed it
// first. Now it has one, and it lives in the store where the refusal is
// already written.
func Ready(endpoint string) Preparation {
	return Preparation{outcome: PreparationReady, endpoint: endpoint}
}

// ReadyWith is a call that may go ahead, with the context the channel chose
// for it - for a call, the integration, account and sender number. Like the
// address, it is a proposal: the store keeps it only when the generation
// opens, and inside a generation the bound one wins.
func ReadyWith(endpoint string, context BoundContext) Preparation {
	return Preparation{outcome: PreparationReady, endpoint: endpoint, context: context}
}

// CallCapacity is what the account a call goes through allows: how many calls
// a second, and how many at once. Read from the provider's configuration when
// the attempt is prepared, and spent by the store before the request goes out.
type CallCapacity struct {
	AccountScope  string
	CPS           int
	MaxConcurrent int
}

// WithCapacity is a call that may go ahead once the account has room for it.
func (p Preparation) WithCapacity(capacity CallCapacity) Preparation {
	p.capacity = &capacity
	return p
}

// Impossible is a refusal nothing will fix on its own: no integration, an
// identity nobody linked, a configuration the provider rejects. It ends the
// commitment where a person will see it.
func Impossible(class, summary string) Preparation {
	return refusal(PreparationPermanent, class, summary)
}

// NoContact is a recipient this provider has no way to reach - no phone, an
// unverified one, a number no integration covers. It ends the commitment
// without calling it a failure, and without stopping the escalation behind
// it: the person was never reachable this way, and that is known in advance.
func NoContact(class, summary string) Preparation {
	return refusal(PreparationNoContact, class, summary)
}

// NotNow is a refusal that may resolve itself: a rate limit local to this
// instance, a configuration being reloaded, a dependency briefly unavailable.
// The commitment waits and tries again.
func NotNow(class, summary string) Preparation {
	return refusal(PreparationTransient, class, summary)
}

func refusal(outcome PreparationOutcome, class, summary string) Preparation {
	if class == "" {
		class = "unstated"
	}
	// Truncated here for the same reason a conclusion is: the journal keeps
	// what a refusal said, and a limit that lives at one call site is a limit
	// the next caller does not have.
	return Preparation{outcome: outcome, errorClass: class, summary: truncate(summary)}
}

// Outcome is which of the three this is.
func (p Preparation) Outcome() PreparationOutcome { return p.outcome }

// Request turns a preparation into what the store is asked for. The mapping
// lives here so a caller cannot assemble half of it: an attempt begun with a
// preparation the worker forgot to report would be a call the journal describes
// as something else entirely.
func (p Preparation) Request(intentID, leaseToken, workerID string) BeginAttemptRequest {
	return BeginAttemptRequest{
		IntentID:      intentID,
		LeaseToken:    leaseToken,
		WorkerID:      workerID,
		Preparation:   p.outcome,
		BoundEndpoint: p.endpoint,
		BoundContext:  p.context,
		Capacity:      p.capacity,
		ErrorClass:    p.errorClass,
		Summary:       p.summary,
	}
}

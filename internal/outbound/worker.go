package outbound

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tokayops/tokayops/internal/metrics"
)

// The worker: one process's share of a family's delivery.
//
// Everything that matters for correctness is in the database. This holds a
// count of how many attempts it is running, and that count bounds THIS process
// rather than the work - two instances know nothing about each other and do not
// need to. The lease is the only thing that arbitrates, and it is a row.
//
// The cycle is deliberately in this order. Expiry and recovery first, because
// they are what returns abandoned work to the queue; then a claim for exactly
// the number of slots that are free. A claim for more than that is a lease
// held in a local queue while it expires - the failure that produces a
// duplicate page out of nothing but impatience.

// outboundStore is the persistence this worker needs, and nothing else. The
// concrete store is passed in at wiring time: a domain package that could reach
// the database directly would eventually reach past its own rules.
type outboundStore interface {
	ExpireDueIntents(ctx context.Context, family string, limit int) ([]Expired, error)
	RecoverStaleAttempts(ctx context.Context, family string, limit int) ([]Recovered, error)
	DueSnapshot(ctx context.Context, family string) ([]ProviderDue, error)
	ClaimDueIntents(ctx context.Context, req ClaimRequest) ([]Leased, error)
	BeginAttempt(ctx context.Context, req BeginAttemptRequest) (BeginAttemptResult, error)
	FinalizeDeliveryAttempt(ctx context.Context, req FinalizeRequest) (FinalizeResult, error)
}

// receiptStore is what a family whose acceptance only means "queued" needs on
// top: the waits that came round, the provider's answers kept and applied, and
// the question asked once the answers are in. Separate from outboundStore so
// that the families that never wait carry none of it.
type receiptStore interface {
	ClaimDueReceipts(ctx context.Context, family string, providers []string, limit int) ([]AwaitingReceipt, error)
	RecordProviderEvent(ctx context.Context, event ProviderEvent) (string, error)
	ApplyProviderEvent(ctx context.Context, eventRowID string,
		translators map[string]EffectTranslator) (ApplyResult, error)
	ReviewReceiptWait(ctx context.Context, intentID string) (ApplyResult, error)
	UnmatchedProviderEvents(ctx context.Context, limit int) ([]string, error)
}

// revocationStore is what a family that takes back calls needs on top: the
// calls nobody needs any more, and the record that the provider was asked.
type revocationStore interface {
	ClaimDueRevocations(ctx context.Context, family string, providers []string, limit int) ([]EffectRef, error)
	RecordRevocation(ctx context.Context, ref EffectRef) error
}

// Channel is one provider as the worker sees it: whether a call may be made,
// how to make it, and what the answer means.
type Channel interface {
	Preparer
	Handler
}

// Worker runs one family's deliveries on one instance.
type Worker struct {
	family   string
	lane     string
	policy   Policy
	workerID string
	pool     int

	store    outboundStore
	channels map[string]Channel

	// receipts and translators are set for a family whose acceptance only
	// means "queued", and nil for the others.
	receipts    receiptStore
	translators map[string]EffectTranslator
	receiving   map[string]ReceiptChannel
	polling     atomic.Bool

	// revocations and revoking are set when a channel can take back what it
	// made. Their pass runs apart from the poll's.
	revocations revocationStore
	revoking    map[string]RevokingChannel
	revokePass  atomic.Bool

	inflight atomic.Int64
	ticks    atomic.Uint64
	running  sync.WaitGroup
}

// NewWorker builds the worker for the paging family.
//
// The channels are keyed by provider. A provider missing from this map is one
// this instance cannot serve, and it is left alone rather than failed: what
// this process was configured with is not a property of the commitment, and an
// instance that ended work its neighbours can do would be the worst kind of
// deployment accident.
func NewWorker(st outboundStore, workerID string, channels map[string]Channel) *Worker {
	worker, err := NewWorkerFor(FamilyNotification, st, workerID, channels)
	if err != nil {
		// PolicyOf knows this family; a build where it does not is a build
		// that cannot page anybody, and it should not start.
		panic(err)
	}
	return worker
}

// NewWorkerFor builds the worker for one family, on its default lane.
//
// The family is a name and the numbers come from PolicyOf, never from the
// caller. Given both, a caller could start a worker whose attempt deadline
// outlives its own lease, or one draining a partition nothing else knows about
// - and the claims of that partition would be invisible to every metric and
// every alert written against the families that exist.
func NewWorkerFor(family string, st outboundStore, workerID string,
	channels map[string]Channel) (*Worker, error) {

	return NewLaneWorker(family, LaneDefault, st, workerID, channels)
}

// NewLaneWorker builds the worker of one lane of a family: the family's
// numbers, the lane's pool, and only the lane's channels.
//
// A lane is a second worker of the same family that serves other providers
// with a pool of its own. Calls run in the paging family, so an escalation is
// still one claim; they run on a lane of their own, so a request to the call
// provider that hangs until its deadline holds a call slot and never a slot a
// direct message is waiting for. The claim already takes only the providers a
// worker serves; the lane is what gives them separate slots.
func NewLaneWorker(family, lane string, st outboundStore, workerID string,
	channels map[string]Channel) (*Worker, error) {

	policy, err := PolicyOf(family)
	if err != nil {
		return nil, err
	}
	pool, err := lanePool(family, lane, policy)
	if err != nil {
		return nil, err
	}
	w := &Worker{
		family:   policy.Family,
		lane:     lane,
		policy:   policy,
		workerID: workerID,
		pool:     pool,
		store:    st,
		channels: channels,
	}

	// A provider whose acceptance only means "queued" is refused at the start
	// rather than at its first delivery when something it needs is missing: a
	// channel that cannot read the provider's events would leave every call it
	// made waiting until the deadline assumed it happened.
	for provider, channel := range channels {
		if _, waits := ReceiptPolicyOf(provider); !waits {
			continue
		}
		receiving, ok := channel.(ReceiptChannel)
		if !ok {
			return nil, fmt.Errorf("outbound: provider %s completes on the provider's word, and its channel cannot read it",
				provider)
		}
		if w.receipts == nil {
			receipts, ok := st.(receiptStore)
			if !ok {
				return nil, fmt.Errorf("outbound: provider %s completes on the provider's word, and the store cannot keep it",
					provider)
			}
			w.receipts = receipts
			w.translators = map[string]EffectTranslator{}
			w.receiving = map[string]ReceiptChannel{}
		}
		w.translators[provider] = receiving
		w.receiving[provider] = receiving

		if revoking, ok := channel.(RevokingChannel); ok {
			if w.revocations == nil {
				revocations, ok := st.(revocationStore)
				if !ok {
					return nil, fmt.Errorf("outbound: provider %s takes back what it made, and the store cannot say what",
						provider)
				}
				w.revocations = revocations
				w.revoking = map[string]RevokingChannel{}
			}
			w.revoking[provider] = revoking
		}
	}
	return w, nil
}

// Run works until the context is cancelled, then waits for what it holds.
func (w *Worker) Run(ctx context.Context) {
	log.Printf("outbound worker %s started: family=%s lane=%s pool=%d providers=%d",
		w.workerID, w.family, w.lane, w.pool, len(w.channels))

	ticker := time.NewTicker(w.policy.ClaimInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			w.drain()
			return
		case <-ticker.C:
			w.tick(ctx)
		}
	}
}

// Drain waits for the attempts this worker already started, and is what Run
// does on its way out.
//
// Exported for the same reason Tick is: something other than the clock has to
// be able to drive the worker, and a caller that can start it without being
// able to WAIT for it leaves goroutines writing to the database after it
// believes the worker has stopped. In a test that is rows appearing during the
// next test's setup; in production it is the answer to a call being thrown
// away, which is what the join in cmd/tokayops exists to prevent.
//
// PRECONDITION: whatever drives this worker has already stopped. Drain waits
// for what is in flight; it does not prevent a tick from starting more, so
// called while a ticker is still running it says nothing about the moment it
// returns. Run satisfies this by draining only after its loop has left.
func (w *Worker) Drain() { w.drain() }

// drain waits for the attempts already in flight.
//
// They are not cancelled with the worker: a call that was made and whose answer
// is thrown away is the one outcome this whole domain exists to avoid, and
// waiting is cheap by comparison. What is not finished by the deadline is left
// to another instance's recovery, which closes it as ambiguous - correct, and
// expensive, which is why the deadline is longer than an attempt.
func (w *Worker) drain() {
	finished := make(chan struct{})
	go func() {
		w.running.Wait()
		close(finished)
	}()

	select {
	case <-finished:
		log.Printf("outbound worker %s stopped", w.workerID)
	case <-time.After(w.policy.ShutdownDeadline):
		log.Printf("outbound worker %s stopped with %d attempts unfinished; "+
			"recovery will close them as ambiguous", w.workerID, w.inflight.Load())
	}
}

// Tick is one pass of the cycle: housekeeping, then a claim for the slots that
// are free.
//
// Exported so that something other than the clock can drive it - a test that
// waited whole seconds per delivery would spend its life asleep - and because
// what a pass DOES is worth naming rather than hiding inside a ticker.
func (w *Worker) Tick(ctx context.Context) { w.tick(ctx) }

func (w *Worker) tick(ctx context.Context) {
	tick := w.ticks.Add(1)
	// Counted first, before anything that could hang: the tick that is stuck
	// in housekeeping is one this counter has to stop showing.
	metrics.OutboundWorkerTicksTotal.WithLabelValues(w.family, w.lane).Inc()

	// Housekeeping runs whether or not this instance has room. It is mostly
	// about work OTHER instances abandoned, and skipping it while busy is how a
	// fleet ends up with a queue nobody is looking after.
	if expired, err := w.store.ExpireDueIntents(ctx, w.family, w.pool); err != nil {
		log.Printf("outbound worker %s: expire: %v", w.workerID, err)
	} else if len(expired) > 0 {
		// The count says how many; the operator needs which. The first few
		// are named, the way the engine names the groups it picked, and the
		// rest are a number - a line that lists a thousand ids is a line
		// nobody reads.
		log.Printf("outbound worker %s: %d commitments passed their deadline unsent: %s",
			w.workerID, len(expired), namedExpired(expired))
	}
	// Recovery commits one attempt per transaction and answers with the ones it
	// closed even when a later one failed - a row held by another transaction
	// past lock_timeout, say. What was committed is real whether or not the
	// pass finished, so it is counted and named FIRST and the error reported
	// after; the other order threw away every closed attempt of a pass that
	// ended early.
	recovered, err := w.store.RecoverStaleAttempts(ctx, w.family, w.pool)
	for _, r := range recovered {
		// One line per attempt, because each is a call whose worker never came
		// back: the operator is going to want to know which, and where the
		// commitment went. The counter beside it is what the alert on "leases
		// are expiring in bulk" reads.
		log.Printf("outbound worker %s: lease expired with an attempt open: intent=%s attempt=%s -> %s (%s)",
			w.workerID, r.IntentID, r.AttemptID, r.To, r.Row)
		metrics.OutboundLeasesExpiredTotal.WithLabelValues(w.family, string(r.To)).Inc()
	}
	if err != nil {
		log.Printf("outbound worker %s: recover: %v", w.workerID, err)
	}

	if w.receipts != nil {
		w.pollReceipts(ctx)
	}
	if w.revocations != nil {
		w.revokeCalls(ctx)
	}

	free := w.pool - int(w.inflight.Load())
	if free <= 0 {
		return
	}

	for _, leased := range w.claim(ctx, free, tick) {
		w.inflight.Add(1)
		w.running.Add(1)
		go func(l Leased) {
			defer w.running.Done()
			defer w.inflight.Add(-1)
			w.serve(ctx, l)
		}(leased)
	}
}

// claim takes work for the free slots, and never more than that.
//
// Two mechanisms rather than one, because both stale numbers exist. The
// allocation is computed from demand a claim could take - not everything that
// is due - and what a claim still fails to get is returned to the remainder and
// offered to somebody else. The rows in between were taken by another instance
// in the milliseconds since the aggregate; that is normal, and a scheduler that
// treated its own aggregate as the truth would idle with work waiting.
func (w *Worker) claim(ctx context.Context, free int, tick uint64) []Leased {
	due, err := w.store.DueSnapshot(ctx, w.family)
	if err != nil {
		log.Printf("outbound worker %s: read the queue: %v", w.workerID, err)
		return nil
	}

	demand := make(map[string]int, len(due))
	fresh := make(map[string]int, len(due))
	for _, provider := range due {
		if _, served := w.channels[provider.Provider]; !served {
			// Not this instance's to take. Claiming it would hold a lease for
			// as long as it lasts and deliver nothing.
			continue
		}
		demand[provider.Provider] = provider.ClaimableDue
		fresh[provider.Provider] = provider.ClaimableFresh
	}

	var taken []Leased
	remaining := free
	for remaining > 0 {
		shares := shareSlots(remaining, demand, tick)
		if len(shares) == 0 {
			break
		}

		got := 0
		for _, provider := range sortedProviders(shares) {
			limit := shares[provider]
			first, retries := splitPhases(limit, fresh[provider],
				demand[provider]-fresh[provider], tick)

			for _, phase := range []struct {
				kind  ClaimPhase
				limit int
			}{{ClaimFirstAttempts, first}, {ClaimRetriesFirst, retries}} {
				if phase.limit == 0 {
					continue
				}
				leased, err := w.store.ClaimDueIntents(ctx, ClaimRequest{
					Family: w.family, Provider: provider, Phase: phase.kind,
					Limit: phase.limit, Lease: w.policy.Lease, WorkerID: w.workerID,
				})
				if err != nil {
					log.Printf("outbound worker %s: claim %s: %v", w.workerID, provider, err)
					break
				}
				taken = append(taken, leased...)
				got += len(leased)
				remaining -= len(leased)

				// Offered is offered, whether or not it produced rows. A
				// first-attempt share that came back short means those rows
				// are gone - somebody else has them - and counting only what
				// arrived would leave the next pass splitting slots towards a
				// queue that is already empty, while the retries beside it
				// wait with the pool half idle.
				if phase.kind == ClaimFirstAttempts {
					if fresh[provider] -= phase.limit; fresh[provider] < 0 {
						fresh[provider] = 0
					}
				}
			}

			// What was offered is off the table either way: rows this instance
			// asked for and did not get belong to somebody else now.
			demand[provider] -= limit
			if demand[provider] < 0 {
				demand[provider] = 0
			}
			if fresh[provider] > demand[provider] {
				fresh[provider] = demand[provider]
			}
			if remaining <= 0 {
				break
			}
		}
		if got == 0 {
			break
		}
	}
	return taken
}

// gateDecision is what the satellite gate said: ask the channel, use the
// preparation it stated, or leave the commitment alone.
type gateDecision int

const (
	gateAsk gateDecision = iota
	gateDecided
	gateSkip
)

// satelliteGate is the domain's own answer for a satellite, before its
// channel is asked. A card with a message: the channel prepares, and the
// endpoint is the card's coordinates. A card that ended without one: a refusal
// the store records only after checking the card again under its lock. No
// card at all cannot happen - every satellite has one by the schema - and is
// a contract violation, counted and left for the lease to expire. A card
// alive without a message is kept out of the queue by the claim's predicate,
// and reaching here means the card was brought back between the claim and
// this read of it: the claim is three statements, not one transaction. That
// is a race, not a defect - the satellite is left alone, and the claim decides
// again when the lease runs out.
func (w *Worker) satelliteGate(intent Intent) (Preparation, gateDecision) {
	if !intent.Satellite() {
		return Preparation{}, gateAsk
	}
	parent := intent.Parent
	switch {
	case parent == nil:
		metrics.OutboundContractViolationsTotal.WithLabelValues("claim", "satellite_without_parent").Inc()
		log.Printf("outbound worker %s: %s is a %s with no card to follow; leaving it",
			w.workerID, intent.ID, intent.TargetKind)
		return Preparation{}, gateSkip
	case parent.ReceiptRecorded:
		return Preparation{}, gateAsk
	case parent.Ended():
		return Impossible(ParentEndedWithoutMessage, fmt.Sprintf(
			"the card %s ended as %s without a message", parent.ID, parent.Status)), gateDecided
	default:
		log.Printf("outbound worker %s: the card %s of %s was brought back after the claim; leaving it for the queue",
			w.workerID, parent.ID, intent.ID)
		return Preparation{}, gateSkip
	}
}

// sortedProviders keeps a pass reproducible. The shares are already decided;
// what the order settles is who is asked first when the last slots run out
// mid-pass, and a map's order would make that different every run.
func sortedProviders(shares map[string]int) []string {
	providers := make([]string, 0, len(shares))
	for provider := range shares {
		providers = append(providers, provider)
	}
	sort.Strings(providers)
	return providers
}

// serve carries one commitment through one attempt.
//
// Three contexts, and the split is the point. Preparation and the two record
// keeping calls get their own short deadlines; the attempt gets the family's.
// None of them is the worker's own context: a shutdown that cancelled the
// recording of a result the provider already accepted would turn a graceful
// stop into a duplicate page.
func (w *Worker) serve(parent context.Context, leased Leased) {
	channel, served := w.channels[leased.Intent.Provider]
	if !served {
		log.Printf("outbound worker %s: nothing here serves %s; leaving %s",
			w.workerID, leased.Intent.Provider, leased.Intent.ID)
		return
	}
	detached := context.WithoutCancel(parent)

	// A satellite is answered by the domain first: what it may do follows
	// from the card, not from anything the channel knows.
	prepared, decided := w.satelliteGate(leased.Intent)
	if decided == gateSkip {
		return
	}
	if decided == gateAsk {
		prepareCtx, cancelPrepare := context.WithTimeout(detached, w.policy.PrepareDeadline)
		prepared = channel.Prepare(prepareCtx, leased.Intent)
		cancelPrepare()
	}

	beginCtx, cancelBegin := w.recording(detached)
	begun, err := w.store.BeginAttempt(beginCtx,
		prepared.Request(leased.Intent.ID, leased.LeaseToken, w.workerID))
	cancelBegin()
	if err != nil {
		log.Printf("outbound worker %s: begin %s: %v", w.workerID, leased.Intent.ID, err)
		return
	}
	if begun.Outcome != BeginStarted {
		// Not an error and not a call: the store decided the attempt does not
		// start - the lease was taken by recovery, the commitment was
		// finalised by an acknowledgement, the preparation refused. The other
		// side of each of those writes its own line; this is the only place
		// the worker that LOST says so, and a log where a claimed commitment
		// simply stops being mentioned is a log that hides the interleaving.
		log.Printf("outbound worker %s: begin %s answered %s", w.workerID, leased.Intent.ID, begun.Outcome)
		return
	}

	// Observed HERE, before the call, because the fact it measures is already
	// durable: the attempt exists and its started_at is committed. Observed
	// after the call instead - as this first did - the distribution would only
	// ever contain attempts that came back, so a provider that hangs and a
	// process that dies would quietly remove exactly the worst measurements
	// from a metric about how long a page takes to go out.
	//
	// Not for a satellite. Its first attempt waits for the card's message,
	// which is a dependency and not a delay of the page; a thread counted here
	// would report the card's latency twice and a little worse.
	if begun.FirstAttemptLatency != nil && !leased.Intent.Satellite() {
		metrics.OutboundAdmissionLatencySeconds.WithLabelValues(w.family).
			Observe(*begun.FirstAttemptLatency)
	}

	attemptCtx, cancelAttempt := context.WithTimeout(detached, w.policy.AttemptDeadline)
	call := Call{
		IntentID:             leased.Intent.ID,
		AttemptID:            begun.AttemptID,
		Provider:             leased.Intent.Provider,
		AttemptKind:          begun.AttemptKind,
		Operation:            begun.Operation,
		Endpoint:             begun.BoundEndpoint,
		ProviderKey:          begun.ProviderKey,
		BoundContext:         begun.BoundContext,
		Receipt:              begun.Receipt,
		ReceiptRef:           begun.ReceiptRef,
		KeyKind:              leased.Intent.KeyKind,
		Family:               w.family,
		Content:              begun.Content,
		Payload:              begun.Payload,
		PayloadSchemaVersion: begun.PayloadSchemaVersion,
	}
	result, execErr := channel.ExecuteAttempt(attemptCtx, call)
	cancelAttempt()

	concluded, breach := Conclude(channel, call, result, execErr)
	if breach != BreachNone {
		// Not fatal to the delivery - the conclusion above is already the safe
		// one - but a channel that does this is wrong, and silence here would
		// keep it wrong.
		metrics.OutboundContractViolationsTotal.WithLabelValues("execute_attempt", string(breach)).Inc()
		log.Printf("outbound worker %s: %s broke its contract on attempt %s (%s); "+
			"recorded as %s", w.workerID, leased.Intent.Provider, begun.AttemptID,
			breach, concluded.Outcome())
	}

	// Counted here rather than after the record below, because this is where
	// the fact is: the call was made and it ended this way. Whether writing it
	// down succeeds is a different question, and the log line at the bottom is
	// what answers it.
	metrics.OutboundAttemptsTotal.WithLabelValues(w.family, leased.Intent.Provider,
		string(begun.Operation), string(concluded.Outcome()), errorClass(concluded)).Inc()

	finalizeCtx, cancelFinalize := w.recording(detached)
	recorded, err := w.store.FinalizeDeliveryAttempt(finalizeCtx, FinalizeRequest{
		AttemptID:  begun.AttemptID,
		LeaseToken: leased.LeaseToken,
		Conclusion: concluded,
	})
	cancelFinalize()
	if err != nil {
		// The attempt stays open and recovery will close it as ambiguous,
		// which is the honest outcome: the call was made and nobody can say
		// what it did.
		log.Printf("outbound worker %s: record the result of %s: %v",
			w.workerID, begun.AttemptID, err)
		return
	}

	// Anything but a plain finalisation means somebody else had already decided
	// this attempt, and that is worth saying out loud. Whether it is a BUG is a
	// separate question - see brokenContract.
	if kind, broken := brokenContract(recorded); broken {
		metrics.OutboundContractViolationsTotal.WithLabelValues("finalize", kind).Inc()
	}
	switch recorded.Outcome {
	case FinalizeFinalized, FinalizeIdempotentRepeat:
	default:
		log.Printf("outbound worker %s: the result of %s was answered %q",
			w.workerID, begun.AttemptID, recorded.Outcome)
	}

	// One line per attempt: this is where an operator sees that TokayOps is
	// still trying, and which delivery of which alert it is trying.
	//
	// What is NOT here is as deliberate as what is. No payload, no token, no
	// provider response body - the summary is the channel's own short
	// classification, already truncated where it was built (NFR-7), and the
	// receipt reference is coordinates rather than content.
	log.Printf("outbound worker %s: intent=%s provider=%s generation=%d attempt=%s "+
		"outcome=%s status=%s%s", w.workerID, leased.Intent.ID, leased.Intent.Provider,
		leased.Intent.GenerationNo, begun.AttemptID, concluded.Outcome(),
		recorded.To, detail(concluded))
}

// namedExpired lists the commitments that expired, the first ten by id with
// the group they belonged to, and the rest as a count.
func namedExpired(expired []Expired) string {
	const shown = 10
	parts := make([]string, 0, shown+1)
	for i, e := range expired {
		if i == shown {
			parts = append(parts, fmt.Sprintf("(and %d more)", len(expired)-shown))
			break
		}
		if e.AlertGroupID != "" {
			parts = append(parts, e.IntentID+" (group "+e.AlertGroupID+")")
		} else {
			parts = append(parts, e.IntentID)
		}
	}
	return strings.Join(parts, ", ")
}

// errorClass is the channel's own classification of a failure, and empty for a
// call that was accepted. It is a label, so it is a closed vocabulary rather
// than a message: an error string here would make a new time series out of
// every distinct failure text.
func errorClass(c Conclusion) string {
	if class := c.Completion().ErrorClass; class != nil {
		return *class
	}
	return ""
}

// detail is what the log line adds beyond the outcome, and it is a closed
// vocabulary on purpose.
//
// Two things used to be here that cannot be. The receipt REFERENCE is
// coordinates - a Slack channel and timestamp, a Telegram chat id - and for a
// direct message the channel IS a working address for the person. And the
// response summary is free text from the provider: on the paths where Slack
// answers oddly it reads "accepted with channel=D0123", which is that same
// address in prose, and on an error path it is whatever the provider felt like
// saying.
//
// Both are kept where they can be REMOVED - the attempt's own record, which
// erasure scrubs. A log cannot be edited afterwards, so what goes in it is only
// what stays true and safe forever: the outcome, the channel's own closed
// classification of a failure, and whether the provider gave us anything at all
// to identify the message by.
func detail(c Conclusion) string {
	completion := c.Completion()
	out := ""
	if completion.ErrorClass != nil && *completion.ErrorClass != "" {
		out += " error_class=" + *completion.ErrorClass
	}
	return out + fmt.Sprintf(" receipt_recorded=%t",
		completion.ReceiptRef != nil && *completion.ReceiptRef != "")
}

// recording bounds one short database call.
//
// Its own deadline, longer than the lock timeout inside the store so that a row
// somebody else holds is refused by the store's own rule rather than by a
// context nobody can explain, and short enough that a database gone quiet does
// not hold a slot for the length of a lease.
func (w *Worker) recording(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, w.policy.RecordDeadline)
}

// brokenContract says whether a finalisation that was not accepted indicates a
// BUG, as opposed to a race the design expects.
//
// The distinction was got wrong once and it matters, because this counter is
// meant to be zero: an alert on it says "go and read the log", and an alert
// that fires on ordinary operation stops being read.
//
// A lost lease is the ordinary case. Recovery reclaims an attempt whose lease
// ran out, the original worker finishes a moment later and its result arrives
// late - which is exactly what fencing is for, and the store keeps that result
// as a durable observation rather than throwing it away. A slow provider is
// enough to produce it.
//
// A lost lease with NOTHING recorded is the other thing entirely: the caller
// could not prove the result was theirs, so it was refused outright. That is a
// stranger finalising somebody else's attempt, and there is no benign way for
// it to happen.
func brokenContract(recorded FinalizeResult) (string, bool) {
	switch recorded.Outcome {
	case FinalizeFinalized, FinalizeIdempotentRepeat:
		return "", false
	case FinalizeLeaseLost:
		if recorded.ObservationRecorded {
			return "", false
		}
		return "foreign_token", true
	default:
		// A conflict is two contradicting accounts of one call; not_found is a
		// result for an attempt that does not exist. Neither is a race.
		return string(recorded.Outcome), true
	}
}

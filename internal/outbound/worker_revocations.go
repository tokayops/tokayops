package outbound

import (
	"context"
	"log"
	"sync"

	"github.com/tokayops/tokayops/internal/metrics"
)

// revokeCalls takes back the calls nobody needs any more.
//
// Its own pass, off the tick and apart from the poll: a poll can take its whole
// deadline, a pass of them several, and a call rings for a minute - a
// revocation queued behind them would arrive after the phone stopped. A pass
// still running when the next tick comes is not started again.
func (w *Worker) revokeCalls(ctx context.Context) {
	if !w.revokePass.CompareAndSwap(false, true) {
		return
	}
	w.running.Add(1)
	go func() {
		defer w.running.Done()
		defer w.revokePass.Store(false)
		w.revocationPass(context.WithoutCancel(ctx))
	}()
}

func (w *Worker) revocationPass(ctx context.Context) {
	providers := make([]string, 0, len(w.revoking))
	for provider := range w.revoking {
		providers = append(providers, provider)
	}
	due, err := w.revocations.ClaimDueRevocations(ctx, w.family, providers, w.pool)
	if err != nil {
		log.Printf("outbound worker %s: claim the calls to take back: %v", w.workerID, err)
		return
	}

	// Side by side, each with its own deadline: one provider that hangs
	// holds back its own request and nobody else's.
	var wg sync.WaitGroup
	for _, ref := range due {
		channel, served := w.revoking[ref.Provider]
		if !served || !channel.Revocable(ref.ProviderStatus) {
			// Answered, or ended in a way nothing has folded in yet: the
			// claim already moved the next look, and the call's own outcome
			// will take it out of the set.
			continue
		}
		wg.Add(1)
		go func(ref EffectRef) {
			defer wg.Done()
			revokeCtx, cancel := context.WithTimeout(ctx, PhoneRevokeDeadline)
			err := channel.Revoke(revokeCtx, ref)
			cancel()
			if err != nil {
				// The provider refused, or did not answer. Counted here and
				// nowhere else: a request it accepted stays silent, and a
				// failure to record an accepted one is a different fault.
				metrics.OutboundCallRevokeFailuresTotal.Inc()
				log.Printf("outbound worker %s: take back %s of %s: %v", w.workerID, ref.ExternalRef, ref.IntentID, err)
				return
			}
			if err := w.revocations.RecordRevocation(ctx, ref); err != nil {
				log.Printf("outbound worker %s: keep the revocation of %s: %v", w.workerID, ref.ExternalRef, err)
				return
			}
			log.Printf("outbound worker %s: took back %s of %s", w.workerID, ref.ExternalRef, ref.IntentID)
		}(ref)
	}
	wg.Wait()
}

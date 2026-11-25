package outbound

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/tokayops/tokayops/internal/metrics"
)

// revokingChannel can take back what it made. Its poll can be told to hang
// until its deadline, the way a provider that stopped answering does.
type revokingChannel struct {
	*receivingChannel
	hang    bool
	refuse  bool
	revoked chan string
}

func (c *revokingChannel) Poll(ctx context.Context, ref EffectRef) (ProviderEvent, error) {
	if c.hang {
		<-ctx.Done()
		return ProviderEvent{}, ctx.Err()
	}
	return c.receivingChannel.Poll(ctx, ref)
}

func (c *revokingChannel) Revocable(status string) bool { return status == "ringing" }

func (c *revokingChannel) Revoke(_ context.Context, ref EffectRef) error {
	if c.refuse {
		return errors.New("the provider refused")
	}
	c.revoked <- ref.ExternalRef
	return nil
}

// revocationFakeStore is the receipt store with the calls to take back.
type revocationFakeStore struct {
	*receiptFakeStore
	rmu      sync.Mutex
	toRevoke []EffectRef
	kept     []string
}

func (f *revocationFakeStore) ClaimDueRevocations(context.Context, string, []string, int) ([]EffectRef, error) {
	f.rmu.Lock()
	defer f.rmu.Unlock()
	due := f.toRevoke
	f.toRevoke = nil
	return due, nil
}

func (f *revocationFakeStore) RecordRevocation(_ context.Context, ref EffectRef) error {
	f.rmu.Lock()
	defer f.rmu.Unlock()
	f.kept = append(f.kept, ref.ExternalRef)
	return nil
}

func newRevocationWorker(t *testing.T, channel *revokingChannel, store *revocationFakeStore) *Worker {
	t.Helper()
	w, err := NewLaneWorker(FamilyNotification, LanePhone, store, "w", map[string]Channel{"phone": channel})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// A poll that hangs to its deadline does not hold back taking back another
// call: the phone rings for a minute, and a revocation behind a stuck poll
// would come after it stopped.
func TestAStuckPollDoesNotHoldBackARevocation(t *testing.T) {
	channel := &revokingChannel{
		receivingChannel: &receivingChannel{fakeChannel: newFakeChannel()},
		hang:             true, revoked: make(chan string, 1),
	}
	store := &revocationFakeStore{receiptFakeStore: &receiptFakeStore{fakeStore: newFakeStore(),
		due: []AwaitingReceipt{{IntentID: "slow", Provider: "phone", Effects: []EffectRef{
			{IntentID: "slow", AttemptID: "a1", ExternalRef: "CA-slow", Provider: "phone"}}}}}}
	w := newRevocationWorker(t, channel, store)

	// The poll is under way, and hanging.
	w.pollReceipts(context.Background())
	store.rmu.Lock()
	store.toRevoke = []EffectRef{{IntentID: "unneeded", AttemptID: "a2", ExternalRef: "CA-ringing",
		Provider: "phone", ProviderStatus: "ringing"}}
	store.rmu.Unlock()
	w.revokeCalls(context.Background())

	select {
	case sid := <-channel.revoked:
		if sid != "CA-ringing" {
			t.Fatalf("took back %s", sid)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the revocation waited for the stuck poll")
	}
	w.running.Wait()
	if len(store.kept) != 1 {
		t.Fatalf("the revocation was kept %d times", len(store.kept))
	}
}

// Only a call the channel can still take back is asked about; a refused
// request is not kept as done, so the next pass asks again.
func TestOnlyARevocableCallIsTakenBackAndARefusalIsNotKept(t *testing.T) {
	channel := &revokingChannel{
		receivingChannel: &receivingChannel{fakeChannel: newFakeChannel()}, revoked: make(chan string, 2),
	}
	store := &revocationFakeStore{receiptFakeStore: &receiptFakeStore{fakeStore: newFakeStore()},
		toRevoke: []EffectRef{
			{IntentID: "i1", AttemptID: "a1", ExternalRef: "CA-answered", Provider: "phone", ProviderStatus: "in-progress"},
			{IntentID: "i2", AttemptID: "a2", ExternalRef: "CA-ringing", Provider: "phone", ProviderStatus: "ringing"},
		}}
	w := newRevocationWorker(t, channel, store)
	before := revokeFailures(t)
	w.revocationPass(context.Background())
	if len(channel.revoked) != 1 || <-channel.revoked != "CA-ringing" {
		t.Fatal("an answered call was taken back, or a ringing one was not")
	}
	if got := revokeFailures(t); got != before {
		t.Fatalf("a revocation the provider accepted counted as a failure: %v to %v", before, got)
	}

	channel.refuse = true
	store.toRevoke = []EffectRef{{IntentID: "i3", AttemptID: "a3", ExternalRef: "CA-3", Provider: "phone",
		ProviderStatus: "ringing"}}
	w.revocationPass(context.Background())
	if len(store.kept) != 1 || strings.Contains(strings.Join(store.kept, ","), "CA-3") {
		t.Fatalf("kept %v; a refused revocation was kept as done", store.kept)
	}
	if got := revokeFailures(t); got != before+1 {
		t.Fatalf("a refused revocation counted %v, want 1", got-before)
	}
}

func revokeFailures(t *testing.T) float64 {
	t.Helper()
	var m dto.Metric
	if err := metrics.OutboundCallRevokeFailuresTotal.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

// A channel that takes back what it made needs a store that can say what.
func TestARevokingChannelNeedsAStoreThatKnowsWhatToTakeBack(t *testing.T) {
	channel := &revokingChannel{receivingChannel: &receivingChannel{fakeChannel: newFakeChannel()}}
	_, err := NewLaneWorker(FamilyNotification, LanePhone, &receiptFakeStore{fakeStore: newFakeStore()},
		"w", map[string]Channel{"phone": channel})
	if err == nil || !strings.Contains(err.Error(), "takes back") {
		t.Fatalf("a store that cannot say what to take back: %v", err)
	}
}

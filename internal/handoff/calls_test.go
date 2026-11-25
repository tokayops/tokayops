package handoff

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tokayops/tokayops/internal/model"
	"github.com/tokayops/tokayops/internal/outbound/keys"
	"github.com/tokayops/tokayops/internal/outbound/providers/twilio"
)

// The snapshot uses the call channel's classification and nothing else. A
// missing Do Not Disturb check is not a reason here, because the interface
// this asks has no way to make that check.

type fakePhoneBook struct {
	contacts map[string]*model.PhoneContact
	rows     []*model.Integration
	cerr     error
	rerr     error
}

func (f *fakePhoneBook) PhoneContacts(context.Context, []string) (map[string]*model.PhoneContact, error) {
	if f.cerr != nil {
		return nil, f.cerr
	}
	return f.contacts, nil
}

func (f *fakePhoneBook) GetIntegrationsByType(model.IntegrationType) ([]*model.Integration, error) {
	if f.rerr != nil {
		return nil, f.rerr
	}
	return f.rows, nil
}

func verifiedNumber(value string) *model.PhoneContact {
	at := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	return &model.PhoneContact{Value: value, VerifiedAt: &at}
}

func coveringUS() []*model.Integration {
	raw, err := json.Marshal(model.TwilioConfig{Coverage: []string{"+1"}})
	if err != nil {
		panic(err)
	}
	return []*model.Integration{{
		ID: "tw-us", Type: model.IntegrationTypeTwilio, Enabled: true, Config: raw,
	}}
}

func TestTheCallSnapshotUsesTheCallChannelReasons(t *testing.T) {
	if twilio.ReasonNoNumber != keys.CallReasonNoNumber ||
		twilio.ReasonUnverified != keys.CallReasonUnverified ||
		twilio.ReasonNotCovered != keys.CallReasonNotCovered {
		t.Fatal("the call channel and the announcement name a different reason")
	}

	book := &fakePhoneBook{
		contacts: map[string]*model.PhoneContact{
			"ada": verifiedNumber("+14155550100"),
			"cy":  {Value: "+14155550102"},
			"dee": verifiedNumber("+79001234567"),
		},
		rows: coveringUS(),
	}
	got, err := (phoneSnapshot{contacts: book, integrations: book}).Reasons(
		[]string{"ada", "bea", "cy", "dee"})
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	want := map[string]string{
		"ada": "",
		"bea": keys.CallReasonNoNumber,
		"cy":  keys.CallReasonUnverified,
		"dee": keys.CallReasonNotCovered,
	}
	for id, reason := range want {
		if got[id] != reason {
			t.Errorf("%s is %q, want %q", id, got[id], reason)
		}
	}
}

func TestACallSnapshotThatCannotReadDoesNotAnswer(t *testing.T) {
	book := &fakePhoneBook{rerr: errors.New("database is down")}
	_, err := (phoneSnapshot{contacts: book, integrations: book}).Reasons([]string{"ada"})
	if err == nil || !strings.Contains(err.Error(), "could not read call integrations") {
		t.Fatalf("the failure is %v", err)
	}

	broken := &fakePhoneBook{rows: []*model.Integration{{
		ID: "tw-us", Type: model.IntegrationTypeTwilio, Enabled: true, Config: []byte("{"),
	}}}
	if _, err := (phoneSnapshot{contacts: broken, integrations: broken}).Reasons([]string{"ada"}); err == nil {
		t.Fatal("an unreadable Twilio config produced a call fact")
	}
}

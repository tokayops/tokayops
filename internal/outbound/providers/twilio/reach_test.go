package twilio

import (
	"testing"
	"time"

	"github.com/tokayops/tokayops/internal/model"
)

func verifiedContact(number string) *model.PhoneContact {
	at := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	return &model.PhoneContact{Value: number, VerifiedAt: &at}
}

func usOnly() []Integration {
	return []Integration{{
		ID:     "tw-us",
		Config: model.TwilioConfig{Coverage: []string{"+1"}, Priority: 1},
	}}
}

func TestAVerifiedCoveredNumberCanBeCalled(t *testing.T) {
	if got := Unreachable(verifiedContact("+14155550100"), usOnly()); got != "" {
		t.Fatalf("reason = %q, want none", got)
	}
}

func TestNoNumberUnverifiedAndUncoveredWillNotBeCalled(t *testing.T) {
	cases := []struct {
		name    string
		contact *model.PhoneContact
		want    string
	}{
		{name: "no contact", want: ReasonNoNumber},
		{name: "empty number", contact: &model.PhoneContact{}, want: ReasonNoNumber},
		{name: "unverified", contact: &model.PhoneContact{Value: "+14155550100"}, want: ReasonUnverified},
		{name: "not covered", contact: verifiedContact("+79001234567"), want: ReasonNotCovered},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Unreachable(tc.contact, usOnly()); got != tc.want {
				t.Fatalf("reason = %q, want %q", got, tc.want)
			}
		})
	}
}

// The rotation is four people. One of them is on duty right now. The count
// is still about all four: a check that only looked at the person on duty
// would call this rotation fine, and it is not.
func TestTheRotationIsCountedNotWhoeverIsOnDuty(t *testing.T) {
	onDuty := "ada"
	members := []string{"ada", "bea", "cy", "dee"}
	contacts := map[string]*model.PhoneContact{
		"ada": verifiedContact("+14155550100"),
		"bea": nil,
		"cy":  {Value: "+14155550102"},
		"dee": verifiedContact("+79001234567"),
	}
	var missed []string
	for _, id := range members {
		reason := Unreachable(contacts[id], usOnly())
		if id == onDuty && reason != "" {
			t.Fatalf("the person on duty is %s", reason)
		}
		if id != onDuty && reason == "" {
			missed = append(missed, id)
		}
	}
	if len(missed) != 0 {
		t.Fatalf("counted as reachable: %v", missed)
	}
}

// A disabled integration is not in the decoded list. Covering never sees it,
// so a number only that integration would have reached is not covered.
func TestASwitchedOffIntegrationDoesNotCover(t *testing.T) {
	if got := Unreachable(verifiedContact("+14155550100"), nil); got != ReasonNotCovered {
		t.Fatalf("reason = %q, want %s", got, ReasonNotCovered)
	}
}

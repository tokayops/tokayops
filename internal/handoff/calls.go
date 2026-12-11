package handoff

import (
	"context"
	"fmt"

	"github.com/tokayops/tokayops/internal/model"
	"github.com/tokayops/tokayops/internal/outbound/keys"
	"github.com/tokayops/tokayops/internal/outbound/providers/twilio"
)

// The phone fact an announcement snapshots. It is the same classification the
// reachability preview uses, and it does not ask about Do Not Disturb: a
// missing check is not a reason calls will not go out.

type phoneContactSource interface {
	PhoneContacts(ctx context.Context, userIDs []string) (map[string]*model.PhoneContact, error)
}

type twilioIntegrationSource interface {
	GetIntegrationsByType(integrationType model.IntegrationType) ([]*model.Integration, error)
}

// phoneSnapshot reads the contacts and the Twilio rows once and classifies
// every asked person. A read that fails is returned: the caller must not
// admit an announcement that claims it looked.
type phoneSnapshot struct {
	contacts     phoneContactSource
	integrations twilioIntegrationSource
}

func (p phoneSnapshot) Reasons(userIDs []string) (map[string]string, error) {
	contacts, err := p.contacts.PhoneContacts(context.Background(), userIDs)
	if err != nil {
		return nil, fmt.Errorf("could not read phone contacts: %w", err)
	}
	rows, err := p.integrations.GetIntegrationsByType(model.IntegrationTypeTwilio)
	if err != nil {
		return nil, fmt.Errorf("could not read call integrations: %w", err)
	}
	decoded, err := twilio.Decode(rows)
	if err != nil {
		return nil, fmt.Errorf("could not read call integrations: %w", err)
	}
	out := make(map[string]string, len(userIDs))
	for _, id := range userIDs {
		reason := twilio.Unreachable(contacts[id], decoded)
		switch reason {
		case "", keys.CallReasonNoNumber, keys.CallReasonUnverified, keys.CallReasonNotCovered:
			out[id] = reason
		default:
			// A reason the call channel learned and the announcement has no
			// sentence for. Refusing here leaves the occurrence unclaimed, so
			// the next build that knows the sentence can still admit it.
			return nil, fmt.Errorf("call reason %q for %s is not one this build announces", reason, id)
		}
	}
	return out, nil
}

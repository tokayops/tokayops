package twilio

import "github.com/tokayops/tokayops/internal/model"

// The reasons a call does not reach a person. They are the no_contact
// classes the call channel already returns. A missing Do Not Disturb check
// is not one of them: the call still goes. Who is on duty this minute is
// not one of them either: that is a question about the rotation, asked by
// the caller, and this only answers for a person it is given.
const (
	ReasonNoNumber   = "no_number"
	ReasonUnverified = "unverified"
	ReasonNotCovered = "not_covered"
)

// Unreachable reports why a call would not reach the person, or "" when it
// would. integrations are the enabled Twilio integrations, already decoded.
// A nil contact is a person with no number.
func Unreachable(contact *model.PhoneContact, integrations []Integration) string {
	switch {
	case contact == nil || contact.Value == "":
		return ReasonNoNumber
	case !contact.Verified():
		return ReasonUnverified
	case len(Covering(integrations, contact.Value)) == 0:
		return ReasonNotCovered
	default:
		return ""
	}
}

package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/tokayops/tokayops/internal/outbound/providers/twilio"
)

// How many people one screen may ask about. A rotation and a month of
// shifts fit under this. A larger body is a client asking for the directory.
const maxCallReachPeople = 200

// callReachRequest is the people a schedule or a policy wants classified.
type callReachRequest struct {
	UserIDs []string `json:"user_ids"`
}

// callReachPerson is one person and, when a call would not reach them, why.
// Reason is empty when it would. The number itself is not here.
type callReachPerson struct {
	UserID string `json:"user_id"`
	Reason string `json:"reason"`
}

// callReachResponse is one row per person asked about, in that order.
type callReachResponse struct {
	People []callReachPerson `json:"people"`
}

// CallReachability godoc
// @Summary Who will not take a call
// @Description For each person, why a call would not reach them: no number, unverified, or not covered. A missing Do Not Disturb check is not a reason. The answer has no phone numbers.
// @Tags phone
// @Accept json
// @Produce json
// @Param body body callReachRequest true "people"
// @Success 200 {object} callReachResponse
// @Failure 400 {object} ErrorResponse
// @Failure 403 {object} ErrorResponse
// @Failure 503 {object} ErrorResponse
// @Router /api/v1/call-reachability [post]
func (a *API) CallReachability(c echo.Context) error {
	if _, ok := a.phoneUser(c); !ok {
		return nil
	}
	if a.phone == nil {
		return c.JSON(http.StatusServiceUnavailable, ErrorResponse{Error: "phone calls are not configured"})
	}
	var req callReachRequest
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, ErrorResponse{Error: "invalid request"})
	}
	ids, err := callReachIDs(req.UserIDs)
	if err != nil {
		return c.JSON(http.StatusBadRequest, ErrorResponse{Error: "too many people"})
	}

	contacts, err := a.phone.PhoneContacts(c.Request().Context(), ids)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, ErrorResponse{Error: "could not read phone contacts"})
	}
	integrations, err := a.twilioIntegrations()
	if err != nil {
		return c.JSON(http.StatusInternalServerError, ErrorResponse{Error: "could not read call integrations"})
	}

	people := make([]callReachPerson, 0, len(ids))
	for _, id := range ids {
		people = append(people, callReachPerson{
			UserID: id,
			Reason: twilio.Unreachable(contacts[id], integrations),
		})
	}
	return c.JSON(http.StatusOK, callReachResponse{People: people})
}

// callReachIDs keeps the first sight of each id, drops blanks, and refuses
// a list no screen of this product can honestly need.
func callReachIDs(raw []string) ([]string, error) {
	if len(raw) > maxCallReachPeople*2 {
		return nil, errTooManyCallPeople
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, id := range raw {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
		if len(out) > maxCallReachPeople {
			return nil, errTooManyCallPeople
		}
	}
	return out, nil
}

var errTooManyCallPeople = errors.New("too many people")

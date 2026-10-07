package store

import (
	"context"
	"fmt"

	"github.com/lib/pq"
	"github.com/tokayops/tokayops/internal/outbound"
)

// Taking back a call nobody needs.
//
// A call is no longer needed when what it was for was withdrawn while it was
// under way - the alert acknowledged - and nothing else it covers is waiting:
// no other call to the same person is due. While one is, the call stays: taken
// back, it would free the person's slot and the waiting call would ring them
// at once.
//
// The condition is read, not announced. It becomes true in more ways than one
// - an acknowledgement while the call waits for its outcome, one while the
// request was still out, the end of the other call it was covering - and a
// door that had to remember to say so is a door that will not. The pass that
// reads it is the worker's own, apart from the poll: a call rings for a
// minute, and a revocation behind a queue of slow polls is one that comes
// after the phone has stopped.

// ClaimDueRevocations takes the calls to take back now, in one family.
//
// No lease: moving the next look forward IS the claim, as for the poll. An
// instance that dies mid-request leaves the call to be taken again then, and
// asking twice changes nothing at the provider.
func (s *Store) ClaimDueRevocations(ctx context.Context, family string, providers []string,
	limit int) ([]outbound.EffectRef, error) {

	if limit <= 0 || len(providers) == 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		UPDATE outbound_effects e
		SET revoke_next_at = clock_timestamp() + make_interval(secs => $4)
		FROM (
			SELECT fx.attempt_id, i.provider, a.bound_context
			FROM outbound_intents i
			JOIN outbound_effects fx ON fx.intent_id = i.id
			JOIN outbound_attempts a ON a.id = fx.attempt_id
			WHERE i.status = 'awaiting_receipt' AND i.obligation_withdrawn_at IS NOT NULL
			  AND i.delivery_family = $1 AND i.provider = ANY($2)
			  AND fx.state = 'in_progress'
			  AND fx.revoke_requested_at IS NULL
			  AND (fx.revoke_next_at IS NULL OR fx.revoke_next_at <= now())
			  AND NOT EXISTS (
			    SELECT 1 FROM outbound_intents waiting
			    WHERE waiting.provider = i.provider AND waiting.status = 'pending'
			      AND waiting.target_ref = i.target_ref AND waiting.id <> i.id
			      AND waiting.not_before <= now()
			      AND (waiting.expires_at IS NULL OR waiting.expires_at > now()))
			ORDER BY fx.attempt_id
			LIMIT $3
			FOR UPDATE OF fx SKIP LOCKED
		) due
		WHERE e.attempt_id = due.attempt_id
		RETURNING e.intent_id, e.attempt_id, e.external_ref, e.provider_status, due.provider, due.bound_context`,
		family, pq.Array(providers), limit, outbound.PhoneRevokeRetry.Seconds())
	if err != nil {
		return nil, fmt.Errorf("claim the calls to take back in %s: %w", family, err)
	}
	defer rows.Close()
	var due []outbound.EffectRef
	for rows.Next() {
		var ref outbound.EffectRef
		var bound []byte
		if err := rows.Scan(&ref.IntentID, &ref.AttemptID, &ref.ExternalRef, &ref.ProviderStatus,
			&ref.Provider, &bound); err != nil {
			return nil, err
		}
		// The account to ask, read strictly: a guess would ask somebody
		// else's account to cancel a call it does not have.
		if ref.Context, err = outbound.DecodeBoundContext(bound); err != nil {
			return nil, fmt.Errorf("read what attempt %s was bound to: %w", ref.AttemptID, err)
		}
		due = append(due, ref)
	}
	return due, rows.Err()
}

// RecordRevocation keeps that the provider took the request to take a call
// back, and brings the commitment's next look forward: a call cancelled before
// it rang sends no callback, and its outcome comes from asking.
//
// The commitment first, then its object - the order of every door that writes
// both.
func (s *Store) RecordRevocation(ctx context.Context, ref outbound.EffectRef) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	intent, _, err := lockIntentTx(ctx, tx, ref.IntentID)
	if err != nil {
		return err
	}
	if intent == nil {
		return nil
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE outbound_effects SET revoke_requested_at = now()
		WHERE attempt_id = $1 AND revoke_requested_at IS NULL`, ref.AttemptID)
	if err != nil {
		return fmt.Errorf("keep the revocation of %s: %w", ref.ExternalRef, err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if err := appendIntentEventTx(ctx, tx, ref.IntentID, nextEventSeq, "revoke_requested",
		"asked the provider to take back "+ref.ExternalRef+": nobody needs it any more",
		outbound.ActorWorker); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE outbound_intents SET receipt_timeout_at = now(), updated_at = now()
		WHERE id = $1 AND status = 'awaiting_receipt'`, ref.IntentID); err != nil {
		return err
	}
	return tx.Commit()
}

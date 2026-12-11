package store

import (
	"context"
	"database/sql"
	"fmt"
)

// What a channel whose acceptance only means "queued" needs from the schema.
//
// A commitment that waits: the moment it is next asked about
// (receipt_timeout_at, reserved since the delivery tables were first built and
// read only now), and the moment the wait ends whatever was heard
// (receipt_deadline). The fact that what it was for no longer needs doing -
// an acknowledgement that arrived while its call was under way - kept apart
// from the status, because the call it made is not undone by it.
//
// outbound_effects is one row per external object an attempt made, keyed by
// the attempt: one attempt makes at most one, and a generation has as many as
// it had attempts that reached the provider. The name is the domain's - it
// does not know the object is a call.
//
// outbound_provider_events is the inbox: everything a provider said, written
// before it is understood, so an event is never lost to a failure between
// receiving it and applying it. An event id is unique only within a provider
// account, and a repeat of it is the same event.

const (
	outboundAwaitingHasWait    = "outbound_intents_awaiting_has_wait"
	outboundAwaitingHasReceipt = "outbound_intents_awaiting_has_receipt"
	outboundEffectStateKnown   = "outbound_effects_state_known"
	outboundEventStateKnown    = "outbound_provider_events_state_known"
)

func applyReceiptSchema(ctx context.Context, tx *sql.Tx) error {
	for _, step := range []struct{ what, sql string }{
		{
			what: "add the wait to the commitments",
			sql: `ALTER TABLE outbound_intents
				ADD COLUMN IF NOT EXISTS receipt_deadline TIMESTAMPTZ,
				ADD COLUMN IF NOT EXISTS obligation_withdrawn_at TIMESTAMPTZ,
				ADD COLUMN IF NOT EXISTS obligation_withdrawn_reason TEXT,
				ADD COLUMN IF NOT EXISTS obligation_withdrawn_actor TEXT`,
		},
		{
			// The first form of the rule asked for a receipt too. A refused
			// repeat whose first call ended in doubt waits with no object
			// known at all - the generation's fate is read from its objects,
			// not from a receipt - so the rule is replaced by its successor.
			what: "drop " + outboundAwaitingHasReceipt,
			sql:  `ALTER TABLE outbound_intents DROP CONSTRAINT IF EXISTS ` + outboundAwaitingHasReceipt,
		},
		{
			// A commitment that waits knows when to ask next and when to stop
			// asking. Without either it is a wait at no time - a row nothing
			// would ever pick up.
			what: "add " + outboundAwaitingHasWait,
			sql: guardedConstraint("outbound_intents", outboundAwaitingHasWait,
				`CHECK (status <> 'awaiting_receipt'
				        OR (receipt_timeout_at IS NOT NULL AND receipt_deadline IS NOT NULL))`),
		},
		{
			// What each attempt was bound to, kept on the attempt: the
			// commitment's own copy is overwritten by the next generation, and
			// a call's account and integration are needed afterwards - to ask
			// about the call, to check the provider's signature on what it
			// says, and to know which integrations already refused.
			what: "add the binding to the attempts",
			sql:  `ALTER TABLE outbound_attempts ADD COLUMN IF NOT EXISTS bound_context JSONB`,
		},
		{
			what: "add the poll's index",
			sql: `CREATE INDEX IF NOT EXISTS idx_outbound_intents_awaiting
				ON outbound_intents (delivery_family, receipt_timeout_at)
				WHERE status = 'awaiting_receipt'`,
		},
		{
			what: "add the external objects",
			sql: `CREATE TABLE IF NOT EXISTS outbound_effects (
				attempt_id      TEXT PRIMARY KEY REFERENCES outbound_attempts(id),
				intent_id       TEXT NOT NULL REFERENCES outbound_intents(id),
				generation_no   INTEGER NOT NULL,
				external_ref    TEXT NOT NULL,
				state           TEXT NOT NULL,
				last_sequence   INTEGER,
				provider_status TEXT NOT NULL,
				updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
			)`,
		},
		{
			what: "add " + outboundEffectStateKnown,
			sql: guardedConstraint("outbound_effects", outboundEffectStateKnown,
				`CHECK (state IN ('in_progress', 'happened', 'not_placed', 'withdrawn'))`),
		},
		{
			what: "index the objects by commitment",
			sql: `CREATE INDEX IF NOT EXISTS idx_outbound_effects_intent
				ON outbound_effects (intent_id)`,
		},
		{
			what: "add the inbox",
			sql: `CREATE TABLE IF NOT EXISTS outbound_provider_events (
				id              TEXT PRIMARY KEY,
				provider        TEXT NOT NULL,
				account_scope   TEXT NOT NULL,
				event_id        TEXT NOT NULL,
				attempt_id      TEXT,
				external_ref    TEXT,
				sequence        INTEGER,
				provider_status TEXT NOT NULL,
				summary         TEXT,
				occurred_at     TIMESTAMPTZ,
				received_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
				state           TEXT NOT NULL DEFAULT 'unmatched',
				UNIQUE (provider, account_scope, event_id)
			)`,
		},
		{
			what: "add " + outboundEventStateKnown,
			sql: guardedConstraint("outbound_provider_events", outboundEventStateKnown,
				`CHECK (state IN ('unmatched', 'applied', 'ignored'))`),
		},
		{
			what: "index the inbox by what is left to apply",
			sql: `CREATE INDEX IF NOT EXISTS idx_outbound_provider_events_unmatched
				ON outbound_provider_events (received_at) WHERE state = 'unmatched'`,
		},
		{
			// A call is taken back once nobody needs it: when that was first
			// asked for, and when to ask again after a request that failed.
			what: "add the revocation to the objects",
			sql: `ALTER TABLE outbound_effects
				ADD COLUMN IF NOT EXISTS revoke_requested_at TIMESTAMPTZ,
				ADD COLUMN IF NOT EXISTS revoke_next_at TIMESTAMPTZ`,
		},
		{
			// The calls whose obligation was withdrawn while they were under
			// way: the revocation pass reads only these, every second.
			what: "index the withdrawn waits",
			sql: `CREATE INDEX IF NOT EXISTS idx_outbound_intents_withdrawn_waits
				ON outbound_intents (id)
				WHERE status = 'awaiting_receipt' AND obligation_withdrawn_at IS NOT NULL`,
		},
		{
			// A person's calls that have not been placed: what a call that is
			// no longer needed for its own alert may still be covering.
			what: "index the calls waiting for a person",
			sql: `CREATE INDEX IF NOT EXISTS idx_outbound_intents_phone_waiting
				ON outbound_intents (target_ref)
				WHERE provider = 'phone' AND status = 'pending'`,
		},
		{
			what: "index the inbox by attempt",
			sql: `CREATE INDEX IF NOT EXISTS idx_outbound_provider_events_attempt
				ON outbound_provider_events (attempt_id)`,
		},
		{
			// When a call first found the account full. Empty until then. A
			// recheck writes the same statement and must not move a value that
			// is already there; the gauge reads it only while the commitment
			// is still pending.
			what: "add the capacity wait to the commitments",
			sql: `ALTER TABLE outbound_intents
				ADD COLUMN IF NOT EXISTS capacity_wait_since TIMESTAMPTZ`,
		},
	} {
		if _, err := tx.ExecContext(ctx, step.sql); err != nil {
			return fmt.Errorf("%s: %w", step.what, err)
		}
	}
	return nil
}

package store

import "fmt"

// A person's phone, and what it takes to call it.
//
// user_contacts is a table rather than a column on users so that a second
// number, or a second kind of contact, is a row and not a migration. One phone
// per person is a partial unique index, and it is the only thing that has to
// go when that changes.
//
// The number is not unique across people: a shared on-call handset is an
// organisation some teams choose.
//
// phone_dnd_checks records that a call from one sender number reached one of
// the person's numbers through Do Not Disturb. It is keyed by both numbers, so a
// change of either leaves no row that matches, and the profile asks for the
// check again without anything having to clear a flag.
//
// phone_calls_log is every call a person asked for - a code or a test call -
// whether or not the provider took it: a call whose outcome is unknown may have
// rung, and it counts against the person's allowance like one that did.
//
// call_capacity and call_reservations are the limiter in front of a provider
// account. The provider queues what it cannot place at once and can hold it
// for a day, outside every deadline and withdrawal this system has, so the
// account's rate and concurrency are spent here, before the request goes out.
// account_scope is the provider's account id rather than an integration id: two
// integrations on one account share its limits, and deleting and recreating an
// integration must not forget what the account is doing.
//
// call_slots is the one row per person every call to them goes through. It
// holds who has the slot and nothing about whether it is held: that is read
// from the owner's commitment and its attempts each time (callSlotState), so
// none of the many ways a commitment ends has to remember to give it back.
// A row is made the first time a call to the person is begun, before anybody
// owns it, so there is always a row to lock. Neither of the owner's columns
// is a foreign key: users are never deleted, and retention deletes commitments
// long after the window has closed - a slot whose owner is gone is free.
//
// capacity_wait_ended_at is the moment a call took the slot, read after the
// slot lock is held. A capacity wait that started at or before that moment is
// over: the person is waiting for the slot, not for the account, and a start
// left in place would be counted again once the slot frees. The waiting
// commitments are not updated to say so. One of them may be an earlier step
// of this escalation, already holding its own row and waiting to lock the
// call that just took the slot, and writing those rows here is the other
// half of that wait. Both this mark and a new capacity_wait_since are
// clock_timestamp(): now() is the start of the transaction, and either
// transaction may have been waiting to lock the slot since then.
func (s *Store) applyPhoneSchema() error {
	if _, err := s.db.Exec(`
	CREATE TABLE IF NOT EXISTS user_contacts (
		id                    TEXT PRIMARY KEY,
		user_id               TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		kind                  TEXT NOT NULL CHECK (kind IN ('phone')),
		value                 TEXT NOT NULL,
		verified_at           TIMESTAMPTZ,
		pinned_integration_id TEXT REFERENCES integrations(id) ON DELETE SET NULL,
		created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
		updated_at            TIMESTAMPTZ NOT NULL DEFAULT now()
	);
	CREATE UNIQUE INDEX IF NOT EXISTS idx_user_contacts_one_phone
		ON user_contacts (user_id) WHERE kind = 'phone';

	CREATE TABLE IF NOT EXISTS phone_dnd_checks (
		user_id       TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		phone_value   TEXT NOT NULL,
		sender_number TEXT NOT NULL,
		confirmed_at  TIMESTAMPTZ NOT NULL,
		PRIMARY KEY (user_id, phone_value, sender_number)
	);

	CREATE TABLE IF NOT EXISTS phone_calls_log (
		id             TEXT PRIMARY KEY,
		user_id        TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		purpose        TEXT NOT NULL CHECK (purpose IN ('verify', 'dnd_check')),
		to_number      TEXT,
		from_number    TEXT NOT NULL,
		integration_id TEXT,
		created_at     TIMESTAMPTZ NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_phone_calls_log_user
		ON phone_calls_log (user_id, created_at);

	CREATE TABLE IF NOT EXISTS call_capacity (
		account_scope TEXT PRIMARY KEY,
		next_free_at  TIMESTAMPTZ NOT NULL DEFAULT now()
	);

	CREATE TABLE IF NOT EXISTS call_reservations (
		id            TEXT PRIMARY KEY,
		account_scope TEXT NOT NULL,
		purpose       TEXT NOT NULL CHECK (purpose IN ('verify', 'dnd_check', 'delivery')),
		user_id       TEXT REFERENCES users(id) ON DELETE SET NULL,
		from_number   TEXT,
		attempt_id    TEXT,
		created_at    TIMESTAMPTZ NOT NULL,
		hold_until    TIMESTAMPTZ NOT NULL,
		released_at   TIMESTAMPTZ
	);
	CREATE INDEX IF NOT EXISTS idx_call_reservations_live
		ON call_reservations (account_scope, hold_until) WHERE released_at IS NULL;
	CREATE INDEX IF NOT EXISTS idx_call_reservations_user
		ON call_reservations (user_id, hold_until) WHERE released_at IS NULL;
	CREATE INDEX IF NOT EXISTS idx_call_reservations_attempt
		ON call_reservations (attempt_id) WHERE attempt_id IS NOT NULL;

	CREATE TABLE IF NOT EXISTS call_slots (
		user_id                TEXT PRIMARY KEY,
		owner_intent_id        TEXT,
		taken_at               TIMESTAMPTZ,
		capacity_wait_ended_at TIMESTAMPTZ
	);
	`); err != nil {
		return fmt.Errorf("build the phone tables: %w", err)
	}
	// A table created before the column existed does not grow it from the
	// CREATE above. The mark has to be there before a second call can take
	// the slot, and startup is the only migration there is.
	if _, err := s.db.Exec(`
		ALTER TABLE call_slots ADD COLUMN IF NOT EXISTS capacity_wait_ended_at TIMESTAMPTZ`); err != nil {
		return fmt.Errorf("add the capacity-wait mark to the call slot: %w", err)
	}
	return nil
}

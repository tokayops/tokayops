package store

import "context"

// ScheduleHasCallStep says whether an escalation step rings this schedule by
// phone: a call step whose target is the schedule. The schedule views ask, to
// count who will not take a call only where a call can reach them.
func (s *Store) ScheduleHasCallStep(ctx context.Context, scheduleID string) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM escalation_steps
			WHERE target_kind = 'call' AND target_type = 'schedule' AND target_id = $1
		)`, scheduleID).Scan(&exists)
	return exists, err
}

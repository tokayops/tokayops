package store

import "context"

// ScheduleHasCallStep includes explicit fallback references and the team's
// effective routes. Like engine.scheduleResolver, a routed step uses the
// team's schedule even if its stored target is empty or stale. On a first
// preview only routing can match, since the schedule has no ID yet.
func (s *Store) ScheduleHasCallStep(ctx context.Context, teamID, scheduleID string) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM escalation_steps
			WHERE target_kind = 'call' AND target_type = 'schedule'
			  AND (
				($2 <> '' AND target_id = $2)
				OR policy_id IN (
					SELECT COALESCE(NULLIF(t.severity_routes ->> severity, ''), t.default_policy_id)
					FROM teams t CROSS JOIN (VALUES ('critical'), ('warning'), ('info')) AS routes(severity)
					WHERE t.id = $1
				)
			  )
		)`, teamID, scheduleID).Scan(&exists)
	return exists, err
}

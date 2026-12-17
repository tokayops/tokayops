package store

import (
	"context"
	"fmt"
	"testing"

	"github.com/tokayops/tokayops/internal/model"
)

// The steps accumulate, and the answer is asked after each one: the three that
// must leave it false are each a way to answer the question wrongly - a step to
// this schedule that is not a call, and a call that does not go to this
// schedule.
func TestScheduleHasCallStep(t *testing.T) {
	s := setupTestDB(t)
	seedTeam(t, s, "devops", "alice")
	seedTeam(t, s, "billing", "bob")
	for _, row := range [][2]string{{"sched-devops", "devops"}, {"sched-billing", "billing"}} {
		if _, err := s.db.Exec(
			`INSERT INTO schedules (id, team_id, config_version, history_complete_from)
			 VALUES ($1, $2, 1, NOW())`, row[0], row[1]); err != nil {
			t.Fatalf("seed schedule %s: %v", row[0], err)
		}
	}

	steps := []struct {
		name string
		step model.EscalationStep
		want bool
	}{
		{"a message to the schedule", model.EscalationStep{
			Provider: "slack", TargetKind: "dm", TargetType: "schedule", TargetID: "sched-devops"}, false},
		{"a call to a person", model.EscalationStep{
			Provider: "phone", TargetKind: "call", TargetType: "user", TargetID: "alice"}, false},
		{"a call to another schedule", model.EscalationStep{
			Provider: "phone", TargetKind: "call", TargetType: "schedule", TargetID: "sched-billing"}, false},
		{"a call to this schedule", model.EscalationStep{
			Provider: "phone", TargetKind: "call", TargetType: "schedule", TargetID: "sched-devops"}, true},
	}

	assertCalled := func(t *testing.T, want bool) {
		t.Helper()
		got, err := s.ScheduleHasCallStep(context.Background(), "sched-devops")
		if err != nil {
			t.Fatalf("ScheduleHasCallStep: %v", err)
		}
		if got != want {
			t.Fatalf("ScheduleHasCallStep = %v, want %v", got, want)
		}
	}

	t.Run("no step at all", func(t *testing.T) { assertCalled(t, false) })
	for i, row := range steps {
		t.Run(row.name, func(t *testing.T) {
			step := row.step
			step.ID = fmt.Sprintf("step-%d", i)
			if err := s.CreateEscalationPolicy(&model.EscalationPolicy{
				ID: fmt.Sprintf("policy-%d", i), Name: row.name,
				Steps: []*model.EscalationStep{&step},
			}); err != nil {
				t.Fatalf("seed %s: %v", row.name, err)
			}
			assertCalled(t, row.want)
		})
	}
}

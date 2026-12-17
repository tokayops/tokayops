package store

import (
	"context"
	"fmt"
	"testing"

	"github.com/tokayops/tokayops/internal/model"
)

// Add the matching team policy last so each earlier step independently
// checks a reason to leave the caption hidden.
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

	teamID := "devops"
	steps := []struct {
		name  string
		owner *string
		step  model.EscalationStep
		want  bool
	}{
		{"a message to the schedule", &teamID, model.EscalationStep{
			Provider: "slack", TargetKind: "dm", TargetType: "schedule", TargetID: "sched-devops"}, false},
		{"a call to a person", &teamID, model.EscalationStep{
			Provider: "phone", TargetKind: "call", TargetType: "user", TargetID: "alice"}, false},
		{"a call to another schedule", &teamID, model.EscalationStep{
			Provider: "phone", TargetKind: "call", TargetType: "schedule", TargetID: "sched-billing"}, false},
		{"a global step with a legacy schedule ID", nil, model.EscalationStep{
			Provider: "phone", TargetKind: "call", TargetType: "schedule", TargetID: "sched-devops"}, false},
		{"a call to this schedule", &teamID, model.EscalationStep{
			Provider: "phone", TargetKind: "call", TargetType: "schedule", TargetID: "sched-devops"}, true},
	}

	assertCalled := func(t *testing.T, want bool) {
		t.Helper()
		got, err := s.ScheduleHasCallStep(context.Background(), "devops", "sched-devops")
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
				ID: fmt.Sprintf("policy-%d", i), Name: row.name, TeamID: row.owner,
				Steps: []*model.EscalationStep{&step},
			}); err != nil {
				t.Fatalf("seed %s: %v", row.name, err)
			}
			assertCalled(t, row.want)
		})
	}
}

func TestScheduleHasCallStepThroughTeamRoutes(t *testing.T) {
	s := setupTestDB(t)
	seedTeam(t, s, "devops")
	seedTeam(t, s, "billing")
	for id, step := range map[string]*model.EscalationStep{
		"empty": {Provider: "phone", TargetKind: "call", TargetType: "schedule"},
		"stale": {Provider: "phone", TargetKind: "call", TargetType: "schedule", TargetID: "old"},
		"user":  {Provider: "phone", TargetKind: "call", TargetType: "user", TargetID: "alice"},
		"dm":    {Provider: "slack", TargetKind: "dm", TargetType: "schedule"},
	} {
		step.ID = "step-" + id
		if err := s.CreateEscalationPolicy(&model.EscalationPolicy{
			ID: id, Name: id, Steps: []*model.EscalationStep{step},
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, scheduleID, defaultID string
		routes                      map[string]string
		want                        bool
	}{
		{"unrouted empty target before first save", "", "", nil, false},
		{"default before first save", "", "empty", nil, true},
		{"empty target", "current", "empty", nil, true},
		{"stale target", "current", "user", map[string]string{"critical": "stale"}, true},
		{"one severity still uses default", "current", "stale", map[string]string{"critical": "user", "info": "dm"}, true},
		{"default fully overridden", "current", "empty", map[string]string{"critical": "user", "warning": "dm", "info": "dm"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := s.UpdateTeam(&model.Team{ID: "devops", Name: "devops", DefaultPolicyID: tc.defaultID, SeverityRoutes: tc.routes}); err != nil {
				t.Fatal(err)
			}
			for _, teamID := range []string{"devops", "billing"} {
				got, err := s.ScheduleHasCallStep(context.Background(), teamID, tc.scheduleID)
				want := teamID == "devops" && tc.want
				if err != nil || got != want {
					t.Fatalf("team %s: got %v, %v; want %v", teamID, got, err, want)
				}
			}
		})
	}
}

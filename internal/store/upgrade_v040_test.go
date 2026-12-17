package store

import (
	"errors"
	"testing"

	"github.com/lib/pq"

	"github.com/tokayops/tokayops/internal/model"
)

// TestAStartUpgradesTheDatabaseOfV040 is the upgrade every installation on
// v0.4.0 makes: the schema exactly as v0.4.0's own start built it
// (testdata/schema-v0.4.0.sql, dumped from it), whose escalation_steps refuses
// a Phone Call step. One start lets the step be saved, and the start after it
// keeps it.
func TestAStartUpgradesTheDatabaseOfV040(t *testing.T) {
	s := throwawayDatabase(t, "schema-v0.4.0.sql")
	call := &model.EscalationPolicy{
		ID: "policy-call", Name: "call the schedule",
		Steps: []*model.EscalationStep{{
			ID: "step-call", PolicyID: "policy-call",
			Provider: "phone", TargetKind: "call", TargetType: "schedule", TargetID: "sched-1",
		}},
	}
	// Refused by that check, and by nothing else: a schema file dumped from a
	// build that already admits calls would let the start below prove nothing.
	var pqErr *pq.Error
	if err := s.CreateEscalationPolicy(call); !errors.As(err, &pqErr) ||
		pqErr.Constraint != "escalation_steps_target_kind_check" {
		t.Fatalf("v0.4.0's database did not refuse the call step the way it is known to (%v): "+
			"the schema file is not v0.4.0's", err)
	}

	if err := s.InitDB(); err != nil {
		t.Fatalf("the start refused v0.4.0's database: %v", err)
	}
	if err := s.CreateEscalationPolicy(call); err != nil {
		t.Fatalf("a Phone Call step after the start: %v", err)
	}

	checkOID := func() int64 {
		t.Helper()
		var oid int64
		if err := s.db.QueryRow(`SELECT oid FROM pg_constraint
			WHERE conrelid = 'escalation_steps'::regclass
			  AND conname = 'escalation_steps_target_kind_check_v2'
			  AND contype = 'c' AND convalidated`).Scan(&oid); err != nil {
			t.Fatalf("read the upgraded check: %v", err)
		}
		return oid
	}
	before := checkOID()
	if err := s.InitDB(); err != nil {
		t.Fatalf("the second start: %v", err)
	}
	if after := checkOID(); after != before {
		t.Fatalf("second start replaced the check: OID %d became %d", before, after)
	}
	stored, err := s.GetEscalationPolicyByID("policy-call")
	if err != nil || len(stored.Steps) != 1 || stored.Steps[0].TargetKind != "call" {
		t.Fatalf("the step after the second start = %+v, %v; want one call step", stored, err)
	}
}

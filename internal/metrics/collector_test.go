package metrics_test

import (
	"context"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/tokayops/tokayops/internal/metrics"
	"github.com/tokayops/tokayops/internal/model"
	"github.com/tokayops/tokayops/internal/store"
)

func TestBusinessCollector_ActiveAlertGroups(t *testing.T) {
	s := store.NewMockStore()

	// Create alert groups in various states
	s.CreateAlertGroup(&model.AlertGroup{
		ID: "ag1", AlertKey: "k1", TeamID: "devops", Severity: "critical",
		Status: model.AlertGroupStatusTriggered,
	})
	s.CreateAlertGroup(&model.AlertGroup{
		ID: "ag2", AlertKey: "k2", TeamID: "devops", Severity: "critical",
		Status: model.AlertGroupStatusNew,
	})
	s.CreateAlertGroup(&model.AlertGroup{
		ID: "ag3", AlertKey: "k3", TeamID: "devops", Severity: "warning",
		Status: model.AlertGroupStatusAcknowledged,
	})
	// Resolved - should NOT count
	s.CreateAlertGroup(&model.AlertGroup{
		ID: "ag4", AlertKey: "k4", TeamID: "devops", Severity: "critical",
		Status: model.AlertGroupStatusResolved,
	})

	collected := collectMetrics(t, s)

	// active_alert_groups{team=devops, severity=critical} = 2
	val := findGaugeValue(t, collected, "active_alert_groups", map[string]string{
		"team": "devops", "severity": "critical",
	})
	if val != 2 {
		t.Errorf("active_alert_groups{devops,critical} = %v, want 2", val)
	}

	// active_alert_groups{team=devops, severity=warning} = 1
	val = findGaugeValue(t, collected, "active_alert_groups", map[string]string{
		"team": "devops", "severity": "warning",
	})
	if val != 1 {
		t.Errorf("active_alert_groups{devops,warning} = %v, want 1", val)
	}
}

// The two on-call gauges are NOT asserted here, and that is a decision rather
// than a gap. They are answers about the revision model, which the mock does
// not implement - it would have to grow a second projection to do so, and two
// implementations of "who is on duty" is exactly what was removed. The mock
// reports zero for both; a test over that would assert the double, not the
// query.
//
// They are covered against a real database in
// store.TestGetMetricsSnapshotOnCallGauges.

func TestBusinessCollector_TeamsWithoutPolicy(t *testing.T) {
	s := store.NewMockStore()
	// Both seed teams have no DefaultPolicyID
	collected := collectMetrics(t, s)

	val := findGaugeValue(t, collected, "teams_without_escalation_policy", nil)
	if val != 2 {
		t.Errorf("teams_without_escalation_policy = %v, want 2", val)
	}

	// Set a policy on devops
	team, _ := s.GetTeamByID("devops")
	team.DefaultPolicyID = "pol1"
	s.UpdateTeam(team)

	collected = collectMetrics(t, s)
	val = findGaugeValue(t, collected, "teams_without_escalation_policy", nil)
	if val != 1 {
		t.Errorf("teams_without_escalation_policy = %v, want 1", val)
	}
}

func TestBusinessCollector_AlertGroupsByStatus(t *testing.T) {
	s := store.NewMockStore()

	// Create alert groups in various statuses
	s.CreateAlertGroup(&model.AlertGroup{
		ID: "ag1", AlertKey: "k1", TeamID: "devops", Severity: "critical",
		Status: model.AlertGroupStatusTriggered,
	})
	s.CreateAlertGroup(&model.AlertGroup{
		ID: "ag2", AlertKey: "k2", TeamID: "devops", Severity: "critical",
		Status: model.AlertGroupStatusTriggered,
	})
	s.CreateAlertGroup(&model.AlertGroup{
		ID: "ag3", AlertKey: "k3", TeamID: "devops", Severity: "critical",
		Status: model.AlertGroupStatusAcknowledged,
	})
	s.CreateAlertGroup(&model.AlertGroup{
		ID: "ag4", AlertKey: "k4", TeamID: "devops", Severity: "critical",
		Status: model.AlertGroupStatusResolved,
	})
	s.CreateAlertGroup(&model.AlertGroup{
		ID: "ag5", AlertKey: "k5", TeamID: "devops", Severity: "warning",
		Status: model.AlertGroupStatusNew,
	})

	collected := collectMetrics(t, s)

	// alert_groups_by_status{team=devops, severity=critical, status=triggered} = 2
	val := findGaugeValue(t, collected, "alert_groups_by_status", map[string]string{
		"team": "devops", "severity": "critical", "status": "triggered",
	})
	if val != 2 {
		t.Errorf("alert_groups_by_status{devops,critical,triggered} = %v, want 2", val)
	}

	// alert_groups_by_status{team=devops, severity=critical, status=acknowledged} = 1
	val = findGaugeValue(t, collected, "alert_groups_by_status", map[string]string{
		"team": "devops", "severity": "critical", "status": "acknowledged",
	})
	if val != 1 {
		t.Errorf("alert_groups_by_status{devops,critical,acknowledged} = %v, want 1", val)
	}

	// Resolved status IS reported (unlike active_alert_groups which excludes it)
	val = findGaugeValue(t, collected, "alert_groups_by_status", map[string]string{
		"team": "devops", "severity": "critical", "status": "resolved",
	})
	if val != 1 {
		t.Errorf("alert_groups_by_status{devops,critical,resolved} = %v, want 1", val)
	}

	// alert_groups_by_status{team=devops, severity=warning, status=new} = 1
	val = findGaugeValue(t, collected, "alert_groups_by_status", map[string]string{
		"team": "devops", "severity": "warning", "status": "new",
	})
	if val != 1 {
		t.Errorf("alert_groups_by_status{devops,warning,new} = %v, want 1", val)
	}
}

func TestBusinessCollector_OutboxEventsByStatus(t *testing.T) {
	s := store.NewMockStore()

	s.CreateOutboxEvent(&model.OutboxEvent{
		ID: "evt-1", EventType: model.OutboxEventFiring, AlertGroupID: "ag-1",
		TeamID: "devops", Payload: []byte(`{}`), Status: model.OutboxEventStatusPending,
	})
	s.CreateOutboxEvent(&model.OutboxEvent{
		ID: "evt-2", EventType: model.OutboxEventFiring, AlertGroupID: "ag-2",
		TeamID: "devops", Payload: []byte(`{}`), Status: model.OutboxEventStatusPending,
	})
	s.CreateOutboxEvent(&model.OutboxEvent{
		ID: "evt-3", EventType: model.OutboxEventFiring, AlertGroupID: "ag-3",
		TeamID: "devops", Payload: []byte(`{}`), Status: model.OutboxEventStatusCompleted,
	})

	collected := collectMetrics(t, s)

	val := findGaugeValue(t, collected, "outbox_events_by_status", map[string]string{"status": "pending"})
	if val != 2 {
		t.Errorf("outbox_events_by_status{pending} = %v, want 2", val)
	}

	val = findGaugeValue(t, collected, "outbox_events_by_status", map[string]string{"status": "completed"})
	if val != 1 {
		t.Errorf("outbox_events_by_status{completed} = %v, want 1", val)
	}
}

// --------------- helpers ---------------

// snapshotStub is a store that answers with exactly one snapshot.
//
// The gauges below are about what the collector EMITS, which the store tests
// cannot see: they read the snapshot struct, and a collector that dropped a
// series would leave every one of them green.
type snapshotStub struct{ snap *model.MetricsSnapshot }

func (s snapshotStub) GetMetricsSnapshot(context.Context) (*model.MetricsSnapshot, error) {
	return s.snap, nil
}

// TestBusinessCollector_CardsBehind. Three series, one of them zero, and an age
// reported exactly as given.
//
// The zero one is the point of the test as much as the others: a gauge nobody
// writes keeps its last value in Prometheus, so a state that stops being
// emitted when it empties goes on reporting the backlog it had.
func TestBusinessCollector_CardsBehind(t *testing.T) {
	reg := prometheus.NewRegistry()
	metrics.RegisterCollectorWith(reg, snapshotStub{snap: &model.MetricsSnapshot{
		OutboundCardsBehind: []model.OutboundCardsBehind{
			{State: "queued", Count: 3},
			{State: "stuck", Count: 1},
			{State: "abandoned", Count: 0},
		},
		OutboundCardStalenessSeconds: 91.5,
	}})

	collected, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	for state, want := range map[string]float64{"queued": 3, "stuck": 1, "abandoned": 0} {
		got := findGaugeValue(t, collected, "outbound_cards_behind",
			map[string]string{"state": state})
		if got != want {
			t.Errorf("outbound_cards_behind{state=%q} = %v, want %v", state, got, want)
		}
	}

	if got := findGaugeValue(t, collected, "outbound_card_staleness_seconds", nil); got != 91.5 {
		t.Errorf("outbound_card_staleness_seconds = %v, want 91.5", got)
	}
}

// The call gauges are emitted at zero from an empty snapshot. A gauge that
// disappears when it empties keeps its last value in Prometheus, and a wait
// that has ended would go on ringing.
func TestTheCallGaugesAreEmittedAtZero(t *testing.T) {
	reg := prometheus.NewRegistry()
	metrics.RegisterCollectorWith(reg, snapshotStub{snap: &model.MetricsSnapshot{}})
	collected, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, name := range []string{
		"outbound_call_receipt_overdue",
		"outbound_call_events_unmatched",
		"outbound_call_capacity_wait_seconds",
	} {
		if got := findGaugeValue(t, collected, name, nil); got != 0 {
			t.Errorf("%s = %v, want 0", name, got)
		}
	}

	reg = prometheus.NewRegistry()
	metrics.RegisterCollectorWith(reg, snapshotStub{snap: &model.MetricsSnapshot{
		OutboundCallReceiptOverdue:      2,
		OutboundCallEventsUnmatched:     1,
		OutboundCallCapacityWaitSeconds: 181,
	}})
	collected, err = reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	if got := findGaugeValue(t, collected, "outbound_call_receipt_overdue", nil); got != 2 {
		t.Errorf("outbound_call_receipt_overdue = %v, want 2", got)
	}
	if got := findGaugeValue(t, collected, "outbound_call_events_unmatched", nil); got != 1 {
		t.Errorf("outbound_call_events_unmatched = %v, want 1", got)
	}
	if got := findGaugeValue(t, collected, "outbound_call_capacity_wait_seconds", nil); got != 181 {
		t.Errorf("outbound_call_capacity_wait_seconds = %v, want 181", got)
	}
}

// collectMetrics registers a fresh collector in a temporary registry, gathers, and returns families.
func collectMetrics(t *testing.T, s store.StoreInterface) []*dto.MetricFamily {
	t.Helper()
	reg := prometheus.NewRegistry()
	metrics.RegisterCollectorWith(reg, s)

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	return families
}

// findGaugeValue finds a gauge metric by name and optional label set.
func findGaugeValue(t *testing.T, families []*dto.MetricFamily, name string, labels map[string]string) float64 {
	t.Helper()
	for _, mf := range families {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			if matchLabels(m, labels) {
				return m.GetGauge().GetValue()
			}
		}
	}
	t.Fatalf("metric %q with labels %v not found", name, labels)
	return 0
}

func matchLabels(m *dto.Metric, want map[string]string) bool {
	if len(want) == 0 {
		return true
	}
	have := make(map[string]string)
	for _, lp := range m.GetLabel() {
		have[lp.GetName()] = lp.GetValue()
	}
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}

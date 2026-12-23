package agent

import (
	"encoding/json"
	"testing"
)

// The model's view is a default-deny allowlist, so an unverified disk reaches
// it only as spend: the orphan verdict has no field to travel in.
func TestUnverifiedDisksReachTheModelWithoutAVerdict(t *testing.T) {
	record := json.RawMessage(`{
		"orphaned_disks":[{"disk_name":"vol-stray","actual_cost":30.4,
			"is_orphaned":true,"match_method":"unmatched"}],
		"unverified_disks":[{"disk_name":"vol-unknown","actual_cost":12.2,
			"is_orphaned":false,"match_method":"unverified",
			"pvc_name":"","estimated_cost":0}]
	}`)

	got, err := projectRecord(toolReconcile, record, "unverified_disks")
	if err != nil {
		t.Fatalf("unverified disks are not readable at all: %v", err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var projected []map[string]any
	if err := json.Unmarshal(raw, &projected); err != nil {
		t.Fatal(err)
	}
	if len(projected) != 1 {
		t.Fatalf("projected %d entries, want 1", len(projected))
	}
	entry := projected[0]
	if _, carried := entry["is_orphaned"]; carried {
		t.Error("is_orphaned reached the model on an unverified disk")
	}
	if cost, ok := entry["actual_cost"].(float64); !ok || cost == 0 {
		t.Errorf("the billed cost did not reach the model: %v", entry["actual_cost"])
	}
	if entry["match_method"] != "unverified" {
		t.Errorf("match_method = %v", entry["match_method"])
	}

	// A confirmed orphan is still readable as one.
	got, err = projectRecord(toolReconcile, record, "orphaned_disks")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(got)
	var orphans []map[string]any
	if err := json.Unmarshal(raw, &orphans); err != nil {
		t.Fatal(err)
	}
	if len(orphans) != 1 || orphans[0]["is_orphaned"] != true {
		t.Errorf("a confirmed orphan lost its verdict: %+v", orphans)
	}
}

// The flag travels with the figure, so an estimate cannot be quoted as a
// workload's own cost.
func TestEstimatedWorkloadCostReachesTheModelLabelled(t *testing.T) {
	record := json.RawMessage(`{"potential_savings_monthly":12.89,"workloads":[
		{"name":"api","namespace":"prod","kind":"Deployment","replicas":2,
		 "status":"spot-ready","reason":"2 replicas","monthly_cost":9.92,
		 "cost_estimated":true},
		{"name":"db","namespace":"prod","kind":"StatefulSet","replicas":2,
		 "status":"not-ready","reason":"StatefulSet","monthly_cost":9.12}]}`)

	got, err := projectRecord(toolSpot, record, "workloads")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var ws []map[string]any
	if err := json.Unmarshal(raw, &ws); err != nil {
		t.Fatal(err)
	}
	if len(ws) != 2 {
		t.Fatalf("projected %d workloads, want 2", len(ws))
	}
	if ws[0]["cost_estimated"] != true {
		t.Error("an estimated cost reached the model with nothing marking it")
	}
	if ws[0]["monthly_cost"] == nil {
		t.Error("the cost itself was withheld; the spend must stay visible")
	}
	if _, marked := ws[1]["cost_estimated"]; marked {
		t.Error("a measured cost was marked estimated")
	}
}

// The qualifier must survive both hops: evidence construction, then projection.
func TestPartialSpotSavingsSurvivesToTheModel(t *testing.T) {
	record := json.RawMessage(`{"potential_savings_monthly":0,"spot_savings_partial":true,
		"workloads":[{"name":"api","namespace":"prod","kind":"Deployment",
		"status":"spot-ready","monthly_cost":18.78,"cost_estimated":true}]}`)

	got, err := projectRecord(toolSpot, record, "spot_savings_partial")
	if err != nil {
		t.Fatalf("the qualifier is not readable by the model: %v", err)
	}
	if got != true {
		t.Errorf("spot_savings_partial projected as %v, want true", got)
	}
	if _, err := projectRecord(toolSpot, record, "potential_savings_monthly"); err != nil {
		t.Fatalf("the aggregate is no longer readable: %v", err)
	}
}

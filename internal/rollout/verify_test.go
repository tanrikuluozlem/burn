package rollout

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tanrikuluozlem/burn/internal/state"
)

func now() time.Time   { return time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC) }
func clock() time.Time { return now() }

func want() Expectation {
	return Expectation{
		RunID: "run-1", OperationDigest: "digest-1", Target: ref(), Container: "api",
		Want: state.ResourceDelta{
			Changed: []string{"cpu", "memory"},
			CPUFrom: state.ResourceValue{Present: true, Quantity: "2"},
			CPUTo:   state.ResourceValue{Present: true, Quantity: "500m"},
			MemFrom: state.ResourceValue{Present: true, Quantity: "4Gi"},
			MemTo:   state.ResourceValue{Present: true, Quantity: "1Gi"},
		},
	}
}

// carrying is a healthy Deployment whose pod template holds the expected
// requests, which is what the existing carrying() fixture deliberately does
// not describe: it has no containers at all.
func carrying() *Workload {
	return &Workload{
		Kind: "Deployment", Namespace: "prod", Name: "api", UID: "uid-1",
		Generation: 7, ObservedGeneration: 7,
		DesiredReplicas: n(3), StatusReplicas: 3, UpdatedReplicas: 3, ReadyReplicas: 3, AvailableReplicas: 3,
		UpdateStrategy: "RollingUpdate",
		Containers: []Container{
			{Name: "api", Requests: map[string]string{"cpu": "500m", "memory": "1Gi"}},
			{Name: "sidecar"},
		},
	}
}

func verify(t *testing.T, w *Workload, e Expectation) *Verification {
	t.Helper()
	v, err := Verify(context.Background(), fixture{w: w}, e, clock)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	return v
}

func TestVerifiedNeedsTheSpecAndTheRollout(t *testing.T) {
	v := verify(t, carrying(), want())
	if v.Result != ResultVerified || !v.SpecMatches || !v.Healthy || !v.Succeeded() {
		t.Fatalf("verification = %+v", v)
	}
	if !v.Answers("run-1", "digest-1") {
		t.Error("the verification does not answer the question it was asked")
	}
	if v.Answers("run-1", "another-digest") || v.Answers("another-run", "digest-1") {
		t.Error("the verification answers a question it was not asked")
	}
}

func TestAHealthyUnrelatedRolloutDoesNotVerify(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Workload)
		result Result
		says   string
	}{
		{"somebody else's values", func(w *Workload) {
			w.Containers[0].Requests["cpu"] = "250m"
		}, ResultContradicted, `requests cpu "250m"`},
		{"the old values still there", func(w *Workload) {
			w.Containers[0].Requests = map[string]string{"cpu": "2", "memory": "4Gi"}
		}, ResultContradicted, "this operation's change writes 500m"},
		{"one of the two changed", func(w *Workload) {
			w.Containers[0].Requests["memory"] = "4Gi"
		}, ResultContradicted, "memory"},
		{"the request removed", func(w *Workload) {
			delete(w.Containers[0].Requests, "cpu")
		}, ResultContradicted, "sets no cpu request"},
		{"a different object under the same name", func(w *Workload) {
			w.UID = "uid-2"
		}, ResultContradicted, "the workload was replaced"},
		{"the named container is gone", func(w *Workload) {
			w.Containers[0].Name = "renamed"
		}, ResultInconclusive, `no container named "api"`},
		{"the container named twice", func(w *Workload) {
			w.Containers = append(w.Containers, Container{Name: "api"})
		}, ResultInconclusive, `names the container "api" 2 times`},
		{"no containers reported", func(w *Workload) {
			w.Containers = nil
		}, ResultInconclusive, "no pod template containers"},
	} {
		w := carrying()
		tc.mutate(w)
		v := verify(t, w, want())

		if v.Result != tc.result {
			t.Errorf("%s: result = %q (%s)", tc.name, v.Result, v.Reason)
			continue
		}
		if !strings.Contains(v.Reason, tc.says) {
			t.Errorf("%s: reason = %q", tc.name, v.Reason)
		}
		if v.SpecMatches || v.Succeeded() {
			t.Errorf("%s: it verified anyway: %+v", tc.name, v)
		}
	}
}

func TestEquivalentQuantitiesVerify(t *testing.T) {
	w := carrying()
	w.Containers[0].Requests = map[string]string{"cpu": "0.5", "memory": "1073741824"}
	if v := verify(t, w, want()); v.Result != ResultVerified {
		t.Fatalf("result = %q: %s", v.Result, v.Reason)
	}
}

func TestStaleGenerationIsPending(t *testing.T) {
	w := carrying()
	w.ObservedGeneration = 6
	v := verify(t, w, want())
	if v.Result != ResultPending || v.SpecMatches {
		t.Fatalf("verification = %+v", v)
	}
	if !strings.Contains(v.Reason, "observed generation 6 of 7") {
		t.Errorf("reason = %q", v.Reason)
	}
}

func TestZeroReplicasIsInconclusive(t *testing.T) {
	w := carrying()
	w.DesiredReplicas = n(0)
	w.StatusReplicas, w.UpdatedReplicas, w.ReadyReplicas, w.AvailableReplicas = 0, 0, 0, 0
	v := verify(t, w, want())
	if v.Result != ResultInconclusive || !v.SpecMatches || v.Healthy {
		t.Fatalf("verification = %+v", v)
	}
	if !strings.Contains(v.Reason, "asks for no replicas") {
		t.Errorf("reason = %q", v.Reason)
	}
}

func TestPartialRolloutIsSpecOnly(t *testing.T) {
	w := carrying()
	w.UpdatedReplicas, w.AvailableReplicas = 1, 1
	v := verify(t, w, want())
	if v.Result != ResultSpecOnly || !v.SpecMatches || v.Healthy || v.Succeeded() {
		t.Fatalf("verification = %+v", v)
	}
	if !strings.Contains(v.Reason, "1 of 3") {
		t.Errorf("reason = %q", v.Reason)
	}
}

func TestFailedProgressIsContradicted(t *testing.T) {
	w := carrying()
	w.Conditions = []Condition{{Type: "Progressing", Status: "False", Reason: "ProgressDeadlineExceeded"}}
	v := verify(t, w, want())
	if v.Result != ResultContradicted || v.Healthy {
		t.Fatalf("verification = %+v", v)
	}
	if !strings.Contains(v.Reason, "progress deadline") {
		t.Errorf("reason = %q", v.Reason)
	}
}

// A configuration in which a template change never propagates is unsupported,
// not slow. Verified against k8s.io/api v0.37.3, apps/v1.
func TestUnsupportedStrategiesAreSaidSo(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Workload)
		says   string
	}{
		{"a StatefulSet on OnDelete", func(w *Workload) {
			w.Kind, w.UpdateStrategy = "StatefulSet", "OnDelete"
		}, "replaced only when somebody deletes them"},
		{"a DaemonSet on OnDelete", func(w *Workload) {
			w.Kind, w.UpdateStrategy = "DaemonSet", "OnDelete"
		}, "replaced only when somebody deletes them"},
		{"a StatefulSet on the alpha Recreate strategy", func(w *Workload) {
			w.Kind, w.UpdateStrategy = "StatefulSet", "Recreate"
		}, "StatefulSetRecreateStrategy feature gate"},
		{"a paused Deployment", func(w *Workload) { w.Paused = true }, "paused"},
	} {
		w := carrying()
		tc.mutate(w)
		v := verify(t, w, want())
		if v.Result != ResultUnsupported {
			t.Errorf("%s: result = %q (%s)", tc.name, v.Result, v.Reason)
			continue
		}
		if !strings.Contains(v.Reason, tc.says) {
			t.Errorf("%s: reason = %q", tc.name, v.Reason)
		}
		if v.SpecMatches || v.Succeeded() {
			t.Errorf("%s: it verified anyway", tc.name)
		}
	}
}

func TestEachKindUsesItsOwnCompletionSignal(t *testing.T) {
	// A StatefulSet is finished when the current revision caught up.
	ss := carrying()
	ss.Kind, ss.UpdateStrategy = "StatefulSet", "RollingUpdate"
	ss.CurrentRevision, ss.UpdateRevision = "rev-2", "rev-2"
	if v := verify(t, ss, want()); v.Result != ResultVerified {
		t.Errorf("statefulset = %q: %s", v.Result, v.Reason)
	}
	ss.CurrentRevision = "rev-1"
	if v := verify(t, ss, want()); v.Result != ResultSpecOnly {
		t.Errorf("mid-update statefulset = %q: %s", v.Result, v.Reason)
	}

	// A DaemonSet counts nodes under its own field names.
	ds := carrying()
	ds.Kind, ds.UpdateStrategy = "DaemonSet", "RollingUpdate"
	ds.DesiredNumberScheduled, ds.UpdatedNumberScheduled, ds.NumberAvailable = 4, 4, 4
	if v := verify(t, ds, want()); v.Result != ResultVerified {
		t.Errorf("daemonset = %q: %s", v.Result, v.Reason)
	}
	ds.UpdatedNumberScheduled = 2
	if v := verify(t, ds, want()); v.Result != ResultSpecOnly {
		t.Errorf("mid-update daemonset = %q: %s", v.Result, v.Reason)
	}

	// A kind Burn does not know is not a success.
	other := carrying()
	other.Kind = "Rollout"
	if v := verify(t, other, want()); v.Result != ResultInconclusive {
		t.Errorf("unknown kind = %q: %s", v.Result, v.Reason)
	}
}

func TestMissingWorkloadAndStatusAreInconclusive(t *testing.T) {
	if v := verify(t, nil, want()); v.Result != ResultInconclusive ||
		!strings.Contains(v.Reason, "was not found") {
		t.Errorf("missing workload = %+v", v)
	}

	ss := carrying()
	ss.Kind, ss.UpdateStrategy = "StatefulSet", "RollingUpdate"
	ss.CurrentRevision, ss.UpdateRevision = "", ""
	if v := verify(t, ss, want()); v.Result != ResultInconclusive ||
		!strings.Contains(v.Reason, "no update revision") {
		t.Errorf("missing status = %+v", v)
	}
}

func TestVerifyRefusesAnUnboundQuestion(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Expectation)
		says   string
	}{
		{"no run", func(e *Expectation) { e.RunID = "" }, "must name the run"},
		{"no operation", func(e *Expectation) { e.OperationDigest = "" }, "must name the operation"},
		{"no container", func(e *Expectation) { e.Container = "" }, "must name the container"},
		{"no resources", func(e *Expectation) { e.Want.Changed = nil }, "must name the resources"},
		{"a resource out of scope", func(e *Expectation) { e.Want.Changed = []string{"gpu"} }, "only cpu and memory"},
	} {
		e := want()
		tc.mutate(&e)
		if _, err := Verify(context.Background(), fixture{w: carrying()}, e, clock); err == nil ||
			!strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: Verify = %v", tc.name, err)
		}
	}
}

// Each of these snapshots is one a counter-comparison would have called
// finished. They follow kubectl's own conditions, read from
// kubernetes/kubectl v0.33.0 pkg/polymorphichelpers/rollout_status.go.

func TestFewerObservedReplicasThanDesiredIsNotComplete(t *testing.T) {
	w := carrying()
	w.DesiredReplicas = n(5)
	// Every status counter agrees — and on three pods, not five.
	w.StatusReplicas, w.UpdatedReplicas, w.ReadyReplicas, w.AvailableReplicas = 3, 3, 3, 3

	v := verify(t, w, want())
	if v.Result != ResultSpecOnly || v.Healthy {
		t.Fatalf("verification = %+v", v)
	}
	if !strings.Contains(v.Reason, "3 of 5 replicas updated") {
		t.Errorf("reason = %q", v.Reason)
	}
}

// Old pods still running the previous spec mean the rollout is not finished,
// even when the new ones are all up. kubectl's condition is
// status.Replicas == UpdatedReplicas.
func TestOldReplicasStillRunningIsNotComplete(t *testing.T) {
	w := carrying()
	w.DesiredReplicas = n(3)
	w.UpdatedReplicas, w.AvailableReplicas, w.ReadyReplicas = 3, 3, 3
	w.StatusReplicas = 5 // two old or surge pods have not gone away

	v := verify(t, w, want())
	if v.Result != ResultSpecOnly || v.Healthy {
		t.Fatalf("verification = %+v", v)
	}
	for _, say := range []string{"5 replicas exist", "2 old or surplus pods"} {
		if !strings.Contains(v.Reason, say) {
			t.Errorf("reason does not say %q: %q", say, v.Reason)
		}
	}
}

func TestReadyIsNotAvailableForAStatefulSet(t *testing.T) {
	w := carrying()
	w.Kind, w.UpdateStrategy = "StatefulSet", "RollingUpdate"
	w.CurrentRevision, w.UpdateRevision = "rev-2", "rev-2"
	w.DesiredReplicas = n(3)
	w.StatusReplicas, w.UpdatedReplicas, w.ReadyReplicas = 3, 3, 3
	w.AvailableReplicas, w.MinReadySeconds = 1, 30 // two are ready, not yet available

	v := verify(t, w, want())
	if v.Result != ResultSpecOnly || v.Healthy {
		t.Fatalf("a StatefulSet whose pods are ready but not available = %+v", v)
	}
	if !strings.Contains(v.Reason, "1 of 3 pods are available") ||
		!strings.Contains(v.Reason, "minReadySeconds=30") {
		t.Errorf("reason = %q", v.Reason)
	}

	// All available: now it is finished.
	w.AvailableReplicas = 3
	if v := verify(t, w, want()); v.Result != ResultVerified {
		t.Fatalf("an available StatefulSet = %q: %s", v.Result, v.Reason)
	}
}

func TestDeploymentAvailabilityIsRequired(t *testing.T) {
	w := carrying()
	w.DesiredReplicas = n(3)
	w.StatusReplicas, w.UpdatedReplicas, w.ReadyReplicas = 3, 3, 3
	w.AvailableReplicas, w.UnavailableReplicas = 2, 1

	v := verify(t, w, want())
	if v.Result != ResultSpecOnly || v.Healthy {
		t.Fatalf("verification = %+v", v)
	}
	if !strings.Contains(v.Reason, "2 of 3 updated replicas are available") {
		t.Errorf("reason = %q", v.Reason)
	}
}

func TestPartitionedStatefulSetUpdatesAreNotConcluded(t *testing.T) {
	w := carrying()
	w.Kind, w.UpdateStrategy = "StatefulSet", "RollingUpdate"
	w.CurrentRevision, w.UpdateRevision = "rev-2", "rev-2"
	w.DesiredReplicas, w.Partition = n(5), n(3)
	w.StatusReplicas, w.UpdatedReplicas, w.ReadyReplicas, w.AvailableReplicas = 5, 2, 5, 5

	v := verify(t, w, want())
	if v.Result != ResultInconclusive || v.Healthy {
		t.Fatalf("verification = %+v", v)
	}
	if !strings.Contains(v.Reason, "partitioned at ordinal 3") {
		t.Errorf("reason = %q", v.Reason)
	}
}

func TestAMissingDesiredCountIsInconclusive(t *testing.T) {
	w := carrying()
	w.DesiredReplicas = nil

	v := verify(t, w, want())
	if v.Result != ResultInconclusive || v.Healthy {
		t.Fatalf("verification = %+v", v)
	}
	if !strings.Contains(v.Reason, "no desired replica count") {
		t.Errorf("reason = %q", v.Reason)
	}
}

func TestMisscheduledDaemonSetPodsAreReported(t *testing.T) {
	w := carrying()
	w.Kind, w.UpdateStrategy = "DaemonSet", "RollingUpdate"
	w.DesiredNumberScheduled, w.UpdatedNumberScheduled, w.NumberAvailable = 4, 4, 4
	w.CurrentNumberScheduled, w.NumberMisscheduled = 4, 2

	v := verify(t, w, want())
	if v.Result != ResultVerified {
		t.Fatalf("verification = %+v", v)
	}
	if !strings.Contains(v.Reason, "2 pods are misscheduled") {
		t.Errorf("the misscheduled pods were not reported: %q", v.Reason)
	}
}

func TestAvailabilityIsNotApplicationHealth(t *testing.T) {
	v := verify(t, carrying(), want())
	if !v.Succeeded() {
		t.Fatal("the fixture is not healthy")
	}
	if v.Observation == nil || !v.Observation.Healthy {
		t.Fatal("no observation was carried")
	}
	// Healthy is documented as a claim about counts, and nothing in the
	// result claims more than that.
	for _, forbidden := range []string{"works", "application is healthy", "verified working"} {
		if strings.Contains(strings.ToLower(v.Reason), forbidden) {
			t.Errorf("the reason overclaims: %q", v.Reason)
		}
	}
}

func TestProvenanceComesOnlyFromVerify(t *testing.T) {
	produced := verify(t, carrying(), want())
	if !produced.FromVerify() {
		t.Fatal("Verify did not stamp provenance")
	}

	assembled := &Verification{
		Result: ResultVerified, RunID: produced.RunID, OperationDigest: produced.OperationDigest,
		Target: produced.Target, Container: produced.Container,
		Expectation: produced.Expectation, At: produced.At,
		SpecMatches: true, Healthy: true,
	}
	switch {
	case assembled.FromVerify():
		t.Error("a struct literal carries provenance")
	case !assembled.Verifies(want()):
		t.Error("the fixture does not carry the right fingerprint")
	case !assembled.Answers("run-1", "digest-1"):
		t.Error("the fixture does not carry the right labels")
	}

	// A copy keeps it; passing one around does not launder it away.
	copied := *produced
	if !copied.FromVerify() {
		t.Error("a copy lost its provenance")
	}
	var nilV *Verification
	if nilV.FromVerify() {
		t.Error("a nil verification reported provenance")
	}
}

func TestCoherentRefusesImpossibleCombinations(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Verification)
		says   string
	}{
		{"healthy without a matching spec", func(v *Verification) { v.SpecMatches = false }, "does not carry"},
		{"verified without health", func(v *Verification) { v.Healthy = false }, "spec_matches=true and healthy=false"},
		{"contradicted and healthy", func(v *Verification) { v.Result = ResultContradicted }, "contradicted"},
		{"unsupported and matching", func(v *Verification) { v.Result = ResultUnsupported }, "unsupported"},
		{"pending and matching", func(v *Verification) { v.Result = ResultPending }, "pending"},
		{"no time", func(v *Verification) { v.At = time.Time{} }, "no time it was taken"},
	} {
		v := verify(t, carrying(), want())
		tc.mutate(v)
		err := v.Coherent()
		if err == nil {
			t.Errorf("%s: Coherent accepted it", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}

	// Every answer Verify actually produces is coherent.
	for _, w := range []*Workload{
		carrying(),
		func() *Workload { w := carrying(); w.UpdatedReplicas = 1; return w }(),
		func() *Workload { w := carrying(); w.ObservedGeneration = 1; return w }(),
		func() *Workload { w := carrying(); w.UID = "uid-9"; return w }(),
		func() *Workload { w := carrying(); w.UpdateStrategy, w.Kind = "OnDelete", "DaemonSet"; return w }(),
	} {
		if err := verify(t, w, want()).Coherent(); err != nil {
			t.Errorf("Verify produced an incoherent answer: %v", err)
		}
	}
	if err := verify(t, nil, want()).Coherent(); err != nil {
		t.Errorf("a missing workload produced an incoherent answer: %v", err)
	}
}

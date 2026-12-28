package operator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/tanrikuluozlem/burn/internal/execute"
	"github.com/tanrikuluozlem/burn/internal/gitops"
	"github.com/tanrikuluozlem/burn/internal/plan"
	"github.com/tanrikuluozlem/burn/internal/policy"
	"github.com/tanrikuluozlem/burn/internal/state"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// deployment is the workload at the generation savedRun records. The fake
// clientset does not maintain resourceVersion or generation itself, so every
// transition in these tests is written out explicitly.
func deployment(uid, rv string) *appsv1.Deployment {
	return deploymentAt(uid, rv, 4, "2")
}

// deploymentAt states the desired-state generation and the cpu request, so a
// test can move one without the other.
func deploymentAt(uid, rv string, generation int64, cpu string) *appsv1.Deployment {
	n := int32(3)
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "prod",
			UID: "11111111-1111-1111-1111-111111111111", ResourceVersion: rv,
			Generation: generation,
			Labels:     map[string]string{"app.kubernetes.io/instance": "shop"}},
		Spec: appsv1.DeploymentSpec{
			Replicas: &n,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "api"}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "api",
					Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse(cpu)}}}}},
			},
		},
	}
}

func pdb() *policyv1.PodDisruptionBudget {
	m := intstr.FromInt32(2)
	return &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "prod"},
		Spec: policyv1.PodDisruptionBudgetSpec{MinAvailable: &m,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}}},
	}
}

func hpa() *autoscalingv2.HorizontalPodAutoscaler {
	return &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "prod"},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: "Deployment", Name: "api"}},
	}
}

func savedRun(t *testing.T, objs ...runtime.Object) (*Boundary, *fake.Clientset, string) {
	t.Helper()
	return savedRunWith(t, &state.OwnershipRef{Application: "shop"}, objs...)
}

// savedRunWith records the run against a stated ownership observation, for the
// cases where the workload under test carries different markers.
func savedRunWith(t *testing.T, own *state.OwnershipRef, objs ...runtime.Object) (*Boundary, *fake.Clientset, string) {
	t.Helper()
	client := fake.NewSimpleClientset(objs...)
	store, err := state.NewDirStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := &Boundary{store: store, client: client, reader: &fakeReader{w: carrying("uid-1")},
		policy: policy.Config{Namespaces: []string{"prod"}, Kinds: []string{"Deployment"},
			MaxReductionPercent: 50, MinReplicas: 2, RequirePDB: true},
		mapping: mapping(), operator: "operator@synthetic.invalid", now: at}

	obs := observed(nil)
	obs.Ownership = own
	run, err := b.Save(testPlan(), obs)
	if err != nil {
		t.Fatal(err)
	}
	return b, client, run.ID
}

// observed is what savedRun records: the object as deployment() describes it,
// the one request it sets, and the manager the cluster names through that
// deployment's instance label.
func observed(baseline *state.Baseline) Observation {
	return Observation{
		Target: state.TargetRef{Kind: "Deployment", Namespace: "prod", Name: "api",
			UID: "11111111-1111-1111-1111-111111111111", ResourceVersion: "4210", Generation: 4},
		PreState: []state.ContainerState{{Name: "api", CPURequest: 2000,
			Presence: &state.RequestPresence{CPU: true}}},
		Ownership: &state.OwnershipRef{Application: "shop"},
		Baseline:  baseline,
	}
}

// approve authorizes a run at the digest the preview reports, which is what
// the boundary requires.
func approve(t *testing.T, b *Boundary, id string, ttl time.Duration) (*state.Run, error) {
	t.Helper()
	prop, err := b.Prepare(context.Background(), id)
	if err != nil {
		return nil, err
	}
	return b.Approve(context.Background(), id, ttl, prop.Digest)
}

func TestSaveRecordsDiscoveryIdentityAndABaseline(t *testing.T) {
	b, _, id := savedRun(t, deployment("", "4210"), pdb())
	run, err := b.Run(id)
	if err != nil {
		t.Fatal(err)
	}
	if run.Target.UID != "11111111-1111-1111-1111-111111111111" ||
		run.Target.ResourceVersion != "4210" || run.Target.Generation != 4 {
		t.Errorf("target = %+v", run.Target)
	}
	if len(run.PreState) != 1 || run.PreState[0].Name != "api" {
		t.Errorf("pre-state = %+v", run.PreState)
	}
	// Dispatch refuses a run with no baseline, so one must be recorded even when
	// no billing evidence was reached.
	if run.Baseline == nil || run.Baseline.Availability != state.AvailabilityUnavailable {
		t.Errorf("baseline = %+v", run.Baseline)
	}
}

// "Unavailable" is a claim that nobody reached the provider. When billing
// evidence was reached, the run must carry it instead.
func TestSaveKeepsTheBillingEvidenceItWasGiven(t *testing.T) {
	b, _, _ := savedRun(t, deployment("", "4210"), pdb())
	// A fresh store: the run id is the plan hash, so the same plan is saved once.
	store, err := state.NewDirStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b.store = store
	cost := 412.50
	given := &state.Baseline{
		CapturedAt: at(), Availability: state.AvailabilityObserved, Provider: "aws",
		Scope: state.BaselineScope{Cluster: true}, ObservedCost: &cost,
		EvidenceID: "evidence-1",
	}
	run, err := b.Save(testPlan(), observed(given))
	if err != nil {
		t.Fatal(err)
	}
	if run.Baseline == nil || run.Baseline.Availability != state.AvailabilityObserved {
		t.Fatalf("baseline = %+v", run.Baseline)
	}
	if run.Baseline.ObservedCost == nil || *run.Baseline.ObservedCost != cost {
		t.Errorf("observed cost = %v, want the figure the provider billed", run.Baseline.ObservedCost)
	}
	if run.Baseline.EvidenceID != "evidence-1" {
		t.Errorf("evidence id = %q", run.Baseline.EvidenceID)
	}
	if run.Phase != state.PhaseRecorded {
		t.Errorf("phase = %q", run.Phase)
	}
}

func TestPrepareRefusesAReplacedWorkload(t *testing.T) {
	d := deployment("", "4210")
	d.UID = "99999999-9999-9999-9999-999999999999"
	b, _, id := savedRun(t, d, pdb())

	_, err := b.Prepare(context.Background(), id)
	if err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Fatalf("Prepare accepted a different object: %v", err)
	}
}

// Policy refuses a workload under an autoscaler unless AllowHPA is set, so the
// autoscaler read has to actually reach the API.
func TestApproveRefusesAnAutoscaledWorkload(t *testing.T) {
	b, _, id := savedRun(t, deployment("", "4210"), pdb(), hpa())
	if _, err := approve(t, b, id, time.Hour); err == nil {
		t.Fatal("approved a workload managed by a HorizontalPodAutoscaler")
	}
}

// An autoscaler read that fails leaves the question unanswered. Reporting "no
// autoscaler" would defeat the control, so the approval must refuse.
func TestApproveFailsClosedWhenAutoscalersCannotBeRead(t *testing.T) {
	b, client, id := savedRun(t, deployment("", "4210"), pdb())
	client.PrependReactor("list", "horizontalpodautoscalers",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, fmt.Errorf("forbidden: no access to autoscaling")
		})
	_, err := approve(t, b, id, time.Hour)
	if err == nil {
		t.Fatal("approved without establishing autoscaler state")
	}
	if !strings.Contains(err.Error(), "autoscaler") {
		t.Errorf("error does not name the unanswered question: %v", err)
	}
}

// RequirePDB gates on this read, so it must answer or refuse. The collector
// reads budgets too, best effort; this is the one approval depends on.
func TestApproveFailsClosedWhenBudgetsCannotBeRead(t *testing.T) {
	b, client, id := savedRun(t, deployment("", "4210"), pdb())
	client.PrependReactor("list", "poddisruptionbudgets",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, fmt.Errorf("forbidden: no access to policy/v1")
		})
	_, err := approve(t, b, id, time.Hour)
	if err == nil {
		t.Fatal("approved without establishing disruption budget state")
	}
	if !strings.Contains(err.Error(), "disruption budget") {
		t.Errorf("error does not name the unanswered question: %v", err)
	}
}

func TestApproveRefusesWhenPolicyRefuses(t *testing.T) {
	// No PodDisruptionBudget, and the policy requires one.
	b, _, id := savedRun(t, deployment("", "4210"))
	if _, err := approve(t, b, id, time.Hour); err == nil {
		t.Fatal("approved a workload policy refuses")
	}
	run, _ := b.Run(id)
	if run.Approval != nil || run.Phase != state.PhaseRecorded {
		t.Error("a refused approval still moved the record")
	}
}

func TestApproveBindsTheApprovalToOneOperation(t *testing.T) {
	b, _, id := savedRun(t, deployment("", "4210"), pdb())
	run, err := approve(t, b, id, time.Hour)
	if err != nil {
		t.Fatalf("Approve: %v", err)
	}
	switch {
	case run.Approval == nil:
		t.Fatal("no approval recorded")
	case run.Approval.OperationDigest == "":
		t.Error("the approval authorizes no particular operation")
	case run.Approval.TargetUID != run.Target.UID:
		t.Error("the approval is bound to another object")
	case run.Approval.Operator != "operator@synthetic.invalid":
		t.Errorf("operator = %q", run.Approval.Operator)
	case run.Phase != state.PhaseApproved:
		t.Errorf("phase = %q", run.Phase)
	}

	// The digest must be the one the prepared operation produces.
	prop, err := b.Prepare(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if prop.Operation.Digest() != run.Approval.OperationDigest {
		t.Error("the approval is bound to a digest the operation does not produce")
	}
}

func TestApproveRefusesASecondApproval(t *testing.T) {
	b, _, id := savedRun(t, deployment("", "4210"), pdb())
	if _, err := approve(t, b, id, time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := approve(t, b, id, time.Hour); err == nil {
		t.Error("a second approval was recorded over the first")
	}
}

func TestApplyRefusesWithoutAnApproval(t *testing.T) {
	b, _, id := savedRun(t, deployment("", "4210"), pdb())
	if _, err := b.Apply(context.Background(), id); err == nil {
		t.Error("dispatched an unapproved run")
	}
}

// A resource-version move alone used to invalidate a run. It no longer does:
// the resource version moves on any write to the object, status included, so
// requiring it to stand still made every recorded run undispatchable for
// reasons unrelated to the change. The desired state is the gate instead, and
// the three cases below are stricter than the one they replace.
//
// The fake clientset maintains neither field, so each transition is written
// out by the test rather than inferred from the fake's behaviour.
func TestApplyAfterTheWorkloadIsObservedAgain(t *testing.T) {
	for _, tc := range []struct {
		name  string
		now   *appsv1.Deployment
		says  string // empty: the dispatch must be allowed to reach the provider
		asked bool
	}{
		{name: "only the resource version moved",
			now: deploymentAt("", "4999", 4, "2"), asked: true},
		{name: "the desired state moved",
			now:  deploymentAt("", "4999", 5, "2"),
			says: "generation 4 became 5"},
		{name: "the workload reports no generation",
			now:  deploymentAt("", "4999", 0, "2"),
			says: "reports no generation now"},
		{name: "the recorded requests no longer hold",
			now:  deploymentAt("", "4999", 4, "1"),
			says: "the workload changed under the plan"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, client, id := savedRun(t, deployment("", "4210"), pdb())
			// A provider is configured so a refusal comes from the gate rather
			// than from an absent credential. It refuses every call, so a
			// dispatch that reaches it fails there and not before.
			pr := &refusingProvider{}
			b.provider = pr
			if _, err := approve(t, b, id, time.Hour); err != nil {
				t.Fatal(err)
			}
			if _, err := client.AppsV1().Deployments("prod").Update(
				context.Background(), tc.now, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}

			_, err := b.Apply(context.Background(), id)
			if err == nil {
				t.Fatal("Apply reported success against a refusing provider")
			}
			if tc.says != "" {
				if !strings.Contains(err.Error(), tc.says) {
					t.Errorf("error does not name the reason: %v", err)
				}
				if len(pr.asked) != 0 {
					t.Error("a refused dispatch still reached the provider")
				}
				return
			}
			if !errors.Is(err, execute.ErrRemoteRefused) {
				t.Errorf("the gate refused a status-only move: %v", err)
			}
			if len(pr.asked) == 0 {
				t.Error("the dispatch never reached the provider")
			}
			// The recorded target is evidence of the read the plan was built
			// on, and is never rewritten to what the cluster says now.
			run, err := b.Run(id)
			if err != nil {
				t.Fatal(err)
			}
			if run.Target.ResourceVersion != "4210" || run.Target.Generation != 4 {
				t.Errorf("the recorded target was rewritten: %+v", run.Target)
			}
		})
	}
}

// Dispatch needs a credential. Without one it must refuse before anything
// remote is attempted, not fail part-way.
func TestApplyWithoutACredentialRefuses(t *testing.T) {
	b, _, id := savedRun(t, deployment("", "4210"), pdb())
	if _, err := approve(t, b, id, time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Apply(context.Background(), id); err == nil {
		t.Error("Apply proceeded with no credential configured")
	}
	run, _ := b.Run(id)
	if run.Operation != nil {
		t.Error("a refused Apply claimed an operation")
	}
}

func TestRollbackApprovalIsSeparateFromTheForwardOne(t *testing.T) {
	b, _, id := savedRun(t, deployment("", "4210"), pdb())
	if _, err := approve(t, b, id, time.Hour); err != nil {
		t.Fatal(err)
	}
	// Nothing has been dispatched, so there is nothing to undo.
	if _, err := b.ApproveRollback(context.Background(), id, time.Hour); err == nil {
		t.Error("approved a rollback of a run that dispatched nothing")
	}
	run, _ := b.Run(id)
	if run.RollbackApproval != nil {
		t.Error("a refused rollback approval was recorded")
	}
}

// The mapping is the operator's. A workload it does not name cannot be executed
// against, whatever the cluster's own annotations claim.
func TestPrepareRefusesAnUnmappedWorkload(t *testing.T) {
	b, _, id := savedRun(t, deployment("", "4210"), pdb())
	b.mapping = gitops.Config{}
	_, err := b.Prepare(context.Background(), id)
	if err == nil {
		t.Fatal("resolved a destination with no mapping")
	}
	if !strings.Contains(err.Error(), "no mapping") {
		t.Errorf("error = %v", err)
	}
}

func TestPreparedProposalReportsTheTrustedDestination(t *testing.T) {
	b, _, id := savedRun(t, deployment("", "4210"), pdb())
	prop, err := b.Prepare(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if prop.Mapping.Source != source() {
		t.Errorf("source = %+v, want the operator's mapping %+v", prop.Mapping.Source, source())
	}
	if !prop.Decision.Allowed {
		t.Errorf("policy refused a compliant workload: %s", prop.Decision.Error())
	}
	if prop.Subject.Replicas != 3 || !prop.Subject.HasPDB || prop.Subject.HasHPA {
		t.Errorf("subject = %+v", prop.Subject)
	}
}

// The preview exists so an operator reads the exact write before authorizing
// it. Producing it must not be an authorization: the run stays unapproved.
func TestPreviewShowsTheOperationWithoutAuthorizingIt(t *testing.T) {
	b, _, id := savedRun(t, deployment("", "4210"), pdb())
	prop, err := b.Prepare(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if prop.Operation.Container != "api" || len(prop.Operation.Patch) == 0 {
		t.Errorf("preview carries no concrete operation: %+v", prop.Operation)
	}
	if prop.Digest == "" || prop.Digest != prop.Operation.Digest() {
		t.Errorf("digest = %q, want the operation's own %q", prop.Digest, prop.Operation.Digest())
	}
	if prop.Operation.Source != source() {
		t.Errorf("destination = %+v, want %+v", prop.Operation.Source, source())
	}
	// The provisional approval the preview needs is never persisted.
	run, err := b.Run(id)
	if err != nil {
		t.Fatal(err)
	}
	if run.Approval != nil {
		t.Errorf("previewing recorded an approval: %+v", run.Approval)
	}
	if run.Phase != state.PhaseRecorded {
		t.Errorf("phase = %s, want the run left where it was", run.Phase)
	}
}

// A refused plan has nothing to preview, and must not be shown a patch that
// policy would not let anyone write.
func TestPreviewOfARefusedPlanCarriesNoOperation(t *testing.T) {
	b, _, id := savedRun(t, deployment("", "4210"))
	prop, err := b.Prepare(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if prop.Decision.Allowed {
		t.Fatal("policy allowed a workload with no PDB")
	}
	if prop.Operation.Container != "" || prop.Digest != "" {
		t.Errorf("a refused plan was shown an operation: %+v", prop.Operation)
	}
}

// Confirming the inspected digest is what binds the approval to the operation
// that was read. The same digest must still approve.
func TestApproveAcceptsTheDigestThatWasInspected(t *testing.T) {
	b, _, id := savedRun(t, deployment("", "4210"), pdb())
	prop, err := b.Prepare(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	run, err := b.Approve(context.Background(), id, time.Hour, prop.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if run.Approval == nil {
		t.Fatal("approval was not recorded")
	}
	after, err := b.Prepare(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if after.Digest != prop.Digest {
		t.Errorf("approving changed the operation: %s then %s", prop.Digest, after.Digest)
	}
}

// A digest from some other inspection is not the one in hand.
func TestApproveRefusesADigestThatWasNeverShown(t *testing.T) {
	b, _, id := savedRun(t, deployment("", "4210"), pdb())
	if _, err := b.Prepare(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	_, err := b.Approve(context.Background(), id, time.Hour, strings.Repeat("a", 64))
	if !errors.Is(err, execute.ErrNotEligible) {
		t.Fatalf("err = %v, want %v", err, execute.ErrNotEligible)
	}
	run, err := b.Run(id)
	if err != nil {
		t.Fatal(err)
	}
	if run.Approval != nil {
		t.Error("a refused approval was recorded")
	}
}

// The destination is read from the operator's mapping at approval time. If it
// moved after the preview, the operator authorized a write to somewhere else.
func TestApproveRefusesAMappingChangedSinceThePreview(t *testing.T) {
	b, _, id := savedRun(t, deployment("", "4210"), pdb())
	prop, err := b.Prepare(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	moved := mapping()
	moved.Rules[0].Source.Path = "apps/api/elsewhere.yaml"
	b.mapping = moved

	_, err = b.Approve(context.Background(), id, time.Hour, prop.Digest)
	if !errors.Is(err, execute.ErrNotEligible) {
		t.Fatalf("err = %v, want %v", err, execute.ErrNotEligible)
	}
	if !strings.Contains(err.Error(), prop.Digest) {
		t.Errorf("the refusal does not name the inspected digest: %v", err)
	}
	run, err := b.Run(id)
	if err != nil {
		t.Fatal(err)
	}
	if run.Approval != nil {
		t.Error("the moved destination was approved")
	}
}

var _ = plan.SchemaVersion

// Fresh evidence is acquired at every authorization and execution boundary,
// not carried over from the approval. A control that appears after a run is
// approved must still stop it.
func TestApplyRefusesPolicyViolationsIntroducedAfterApproval(t *testing.T) {
	for _, tc := range []struct {
		name string
		at   func(*testing.T, *Boundary, *fake.Clientset)
		says string
	}{
		{"an autoscaler appeared", func(t *testing.T, b *Boundary, c *fake.Clientset) {
			if _, err := c.AutoscalingV2().HorizontalPodAutoscalers("prod").Create(
				context.Background(), hpa(), metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		}, "HorizontalPodAutoscaler manages this workload"},
		{"the disruption budget was removed", func(t *testing.T, b *Boundary, c *fake.Clientset) {
			if err := c.PolicyV1().PodDisruptionBudgets("prod").Delete(
				context.Background(), "api", metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
		}, "no PodDisruptionBudget"},
		{"the cluster now names another manager", func(t *testing.T, b *Boundary, c *fake.Clientset) {
			moved := deployment("", "4210")
			moved.Labels["app.kubernetes.io/instance"] = "someone-elses-app"
			if _, err := c.AppsV1().Deployments("prod").Update(
				context.Background(), moved, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		}, "cluster reports"},
		{"the trusted destination moved", func(t *testing.T, b *Boundary, c *fake.Clientset) {
			moved := expectingOwner()
			moved.Rules[0].Source.Path = "apps/api/elsewhere.yaml"
			b.mapping = moved
		}, "different operation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, client, id := savedRun(t, deployment("", "4210"), pdb())
			b.mapping = expectingOwner()
			pr := &refusingProvider{}
			b.provider = pr
			if _, err := approve(t, b, id, time.Hour); err != nil {
				t.Fatal(err)
			}

			tc.at(t, b, client)

			_, err := b.Apply(context.Background(), id)
			if err == nil {
				t.Fatal("dispatched after the ground moved")
			}
			if !strings.Contains(err.Error(), tc.says) {
				t.Errorf("error does not name the reason: %v", err)
			}
			if len(pr.asked) != 0 {
				t.Error("a refused dispatch still reached the provider")
			}
		})
	}
}

// An approval is a decision with a lifetime. Dispatch evaluates it against the
// execution clock, which a caller cannot backdate.
func TestApplyRefusesAnExpiredAuthorization(t *testing.T) {
	b, _, id := savedRun(t, deployment("", "4210"), pdb())
	pr := &refusingProvider{}
	b.provider = pr
	if _, err := approve(t, b, id, time.Minute); err != nil {
		t.Fatal(err)
	}
	// Time passes. Nothing about the workload changed.
	b.now = func() time.Time { return at().Add(time.Hour) }

	_, err := b.Apply(context.Background(), id)
	if err == nil {
		t.Fatal("dispatched on an expired approval")
	}
	if !strings.Contains(err.Error(), "expired") {
		t.Errorf("error does not name the reason: %v", err)
	}
	if len(pr.asked) != 0 {
		t.Error("a refused dispatch still reached the provider")
	}
}

// expectingOwner is the mapping with the operator's statement of who manages
// the workload. The cluster's markers are read only to notice disagreement.
func expectingOwner() gitops.Config {
	m := mapping()
	m.Rules[0].Expect = gitops.ExpectedOwnership{Application: "shop"}
	return m
}

// The preview exists so an operator authorizes the operation they read. The
// boundary requires them to name it: an approval granted without one would be
// granted to whatever the destination, patch and policy happen to resolve to
// at that instant, which is the thing the preview prevents. The requirement is
// here rather than in the CLI so no caller can skip it.
func TestApproveRequiresTheInspectedDigestAtTheBoundary(t *testing.T) {
	prepared := func(t *testing.T) (*Boundary, string, string) {
		t.Helper()
		b, _, id := savedRun(t, deployment("", "4210"), pdb())
		prop, err := b.Prepare(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		return b, id, prop.Digest
	}

	for _, tc := range []struct {
		name   string
		digest func(valid string) string
		says   string
	}{
		{"empty", func(string) string { return "" }, "needs the digest"},
		{"too short", func(string) string { return "abc123" }, "not an operation digest"},
		{"not hexadecimal", func(string) string { return strings.Repeat("z", 64) },
			"not an operation digest"},
		{"upper case", func(v string) string { return strings.ToUpper(v) },
			"not an operation digest"},
		{"right shape, wrong operation", func(string) string { return strings.Repeat("a", 64) },
			"the operation now resolves to"},
		{"one character off", func(v string) string {
			if v[63] == 'a' {
				return v[:63] + "b"
			}
			return v[:63] + "a"
		}, "the operation now resolves to"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, id, valid := prepared(t)

			_, err := b.Approve(context.Background(), id, time.Hour, tc.digest(valid))
			if err == nil {
				t.Fatal("an authorization was granted")
			}
			if !errors.Is(err, execute.ErrNotEligible) {
				t.Errorf("err = %v, want %v", err, execute.ErrNotEligible)
			}
			if !strings.Contains(err.Error(), tc.says) {
				t.Errorf("the refusal does not say why: %v", err)
			}

			// Nothing may be left behind by a refusal.
			run, err := b.Run(id)
			if err != nil {
				t.Fatal(err)
			}
			if run.Approval != nil {
				t.Errorf("a refused approval was persisted: %+v", run.Approval)
			}
			if run.Phase != state.PhaseRecorded {
				t.Errorf("phase = %s, want the run left where it was", run.Phase)
			}
			if len(run.History) != 0 {
				t.Errorf("a refused approval appended history: %+v", run.History)
			}

			// And the exact digest still works afterwards, so the refusal did
			// not poison the run.
			if _, err := b.Approve(context.Background(), id, time.Hour, valid); err != nil {
				t.Errorf("the inspected digest was refused after an earlier refusal: %v", err)
			}
		})
	}
}

// Ownership markers are an observation. They must not become a destination, a
// permission, or something a run can quietly outlive.
func TestOwnershipContinuityAcrossTheLifecycle(t *testing.T) {
	// relabel rewrites the workload's ownership markers in the fake cluster.
	relabel := func(t *testing.T, c *fake.Clientset, labels, annotations map[string]string) {
		t.Helper()
		d := deployment("", "4210")
		d.Labels = map[string]string{"app": "api"}
		for k, v := range labels {
			d.Labels[k] = v
		}
		d.Annotations = annotations
		if _, err := c.AppsV1().Deployments("prod").Update(
			context.Background(), d, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name        string
		labels      map[string]string
		annotations map[string]string
		says        string // empty: the change must be allowed through to the provider
	}{
		{name: "unchanged",
			labels: map[string]string{"app.kubernetes.io/instance": "shop"}},
		{name: "the application changed",
			labels: map[string]string{"app.kubernetes.io/instance": "someone-elses-app"},
			says:   "a change of manager"},
		{name: "markers were removed",
			labels: map[string]string{},
			says:   "a change of manager"},
		{name: "a controller took it over",
			labels: map[string]string{"kustomize.toolkit.fluxcd.io/name": "shop"},
			says:   "a change of manager"},
		{name: "two controllers claim it",
			labels: map[string]string{
				"app.kubernetes.io/instance":       "shop",
				"kustomize.toolkit.fluxcd.io/name": "shop",
				"helm.toolkit.fluxcd.io/name":      "shop"},
			says: "more than one controller"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, client, id := savedRun(t, deployment("", "4210"), pdb())
			pr := &refusingProvider{}
			b.provider = pr
			if _, err := approve(t, b, id, time.Hour); err != nil {
				t.Fatal(err)
			}

			relabel(t, client, tc.labels, tc.annotations)

			_, err := b.Apply(context.Background(), id)
			if err == nil {
				t.Fatal("Apply reported success against a refusing provider")
			}
			if tc.says != "" {
				if !strings.Contains(err.Error(), tc.says) {
					t.Errorf("error does not name the reason: %v", err)
				}
				if len(pr.asked) != 0 {
					t.Error("a refused dispatch still reached the provider")
				}
				return
			}
			if !errors.Is(err, execute.ErrRemoteRefused) {
				t.Errorf("unchanged ownership was refused: %v", err)
			}
			if len(pr.asked) == 0 {
				t.Error("the dispatch never reached the provider")
			}
		})
	}
}

// A workload nobody manages is ordinary. It must not be refused for lacking
// markers, and the destination still comes from the operator's mapping.
func TestAnUnmanagedWorkloadIsExecutable(t *testing.T) {
	bare := deployment("", "4210")
	bare.Labels = map[string]string{"app": "api"}

	b, _, id := savedRunWith(t, &state.OwnershipRef{}, bare, pdb())
	pr := &refusingProvider{}
	b.provider = pr
	if _, err := approve(t, b, id, time.Hour); err != nil {
		t.Fatalf("an unmanaged workload could not be approved: %v", err)
	}
	_, err := b.Apply(context.Background(), id)
	if !errors.Is(err, execute.ErrRemoteRefused) {
		t.Errorf("an unmanaged workload was refused by the gate: %v", err)
	}
	if len(pr.asked) == 0 {
		t.Error("the dispatch never reached the provider")
	}
	// The destination is the operator's, not something read off the workload.
	if pr.asked[0] != source() {
		t.Errorf("destination = %+v, want the mapping's %+v", pr.asked[0], source())
	}
}

// A run recorded before ownership was carries no evidence that the manager is
// still the one the plan was built against. It fails closed at every boundary
// that could lead to a write, and stays readable.
func TestARunWithoutRecordedOwnershipCannotExecute(t *testing.T) {
	b, _, id := savedRunWith(t, nil, deployment("", "4210"), pdb())
	pr := &refusingProvider{}
	b.provider = pr

	const says = "before the cluster's ownership markers were"
	for name, call := range map[string]func() error{
		"Prepare": func() error { _, err := b.Prepare(context.Background(), id); return err },
		"Approve": func() error {
			_, err := b.Approve(context.Background(), id, time.Hour, strings.Repeat("0", 64))
			return err
		},
		"Apply": func() error { _, err := b.Apply(context.Background(), id); return err },
	} {
		err := call()
		if !errors.Is(err, execute.ErrNotEligible) {
			t.Errorf("%s = %v, want %v", name, err, execute.ErrNotEligible)
			continue
		}
		if !strings.Contains(err.Error(), says) {
			t.Errorf("%s does not say why: %v", name, err)
		}
	}
	if len(pr.asked) != 0 {
		t.Error("a refused run still reached the provider")
	}
	run, err := b.Run(id)
	if err != nil {
		t.Fatalf("the record became unreadable: %v", err)
	}
	if run.Approval != nil {
		t.Error("an authorization was persisted")
	}
}

// Withdrawing is operator-only and needs a credential; it reaches the Git
// host and nothing else.
func TestWithdrawWithoutACredentialRefuses(t *testing.T) {
	b, _, id := savedRun(t, deployment("", "4210"), pdb())
	b.provider = nil

	_, err := b.Withdraw(context.Background(), id)
	if !errors.Is(err, execute.ErrNotEligible) {
		t.Fatalf("err = %v, want %v", err, execute.ErrNotEligible)
	}
	if !strings.Contains(err.Error(), "credential") {
		t.Errorf("the refusal does not name the missing credential: %v", err)
	}
}

// A run that never dispatched has no request to close, and the refusal comes
// from the record rather than from the Git host.
func TestWithdrawRefusesARunThatDispatchedNothing(t *testing.T) {
	b, _, id := savedRun(t, deployment("", "4210"), pdb())
	pr := &refusingProvider{}
	b.provider = pr

	_, err := b.Withdraw(context.Background(), id)
	if !errors.Is(err, execute.ErrNotEligible) {
		t.Fatalf("err = %v, want %v", err, execute.ErrNotEligible)
	}
	if len(pr.asked) != 0 {
		t.Error("a run with nothing to withdraw still reached the provider")
	}
}

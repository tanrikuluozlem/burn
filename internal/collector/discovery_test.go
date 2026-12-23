package collector

import (
	"context"
	"errors"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// discoverableCluster carries one of each resource discovery depends on.
func discoverableCluster() *fake.Clientset {
	replicas := int32(3)
	minAvail := intstr.FromInt32(2)
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "prod"},
		Spec: appsv1.DeploymentSpec{Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "api"}}}},
	}
	pdb := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "prod"},
		Spec: policyv1.PodDisruptionBudgetSpec{MinAvailable: &minAvail,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}}},
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "prod"},
		Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer},
		Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{
			Ingress: []corev1.LoadBalancerIngress{{Hostname: "svc-lb.example.invalid"}}}},
	}
	ing := &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "prod"},
		Status: networkingv1.IngressStatus{LoadBalancer: networkingv1.IngressLoadBalancerStatus{
			Ingress: []networkingv1.IngressLoadBalancerIngress{{Hostname: "ing-lb.example.invalid"}}}},
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "prod"},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pv-1"},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-1"},
		Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{
			CSI: &corev1.CSIPersistentVolumeSource{VolumeHandle: "vol-0abc123"}}},
	}
	return fake.NewSimpleClientset(dep, pdb, svc, ing, pvc, pv)
}

func failEveryList(c *fake.Clientset, resource string) {
	c.PrependReactor("list", resource, func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("synthetic API failure")
	})
}

// failAfterFirstPage answers one page promising more, then fails: a continue
// token expires after a few minutes and the server answers 410.
func failAfterFirstPage(c *fake.Clientset, resource string, firstPage runtime.Object) {
	calls := 0
	c.PrependReactor("list", resource, func(k8stesting.Action) (bool, runtime.Object, error) {
		calls++
		if calls == 1 {
			return true, firstPage, nil
		}
		return true, nil, errors.New("410 ResourceExpired: continue token expired")
	})
}

// Absence is a finding only when the read completed.
func TestSuccessfulEmptyReadIsComplete(t *testing.T) {
	info, err := (&Collector{client: fake.NewSimpleClientset()}).Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	d := info.Discovery
	if d.Services != ReadComplete || d.Ingresses != ReadComplete || d.PDBs != ReadComplete ||
		d.PVCs != ReadComplete || d.PVs != ReadComplete {
		t.Errorf("an empty cluster read as %+v, want every listing complete", d)
	}
	if !d.LoadBalancersEstablished() {
		t.Error("an empty cluster did not establish load balancer discovery")
	}
	if !d.DisksEstablished() {
		t.Error("an empty cluster did not establish disk discovery")
	}
}

func TestNormalCollectionIsComplete(t *testing.T) {
	info, err := (&Collector{client: discoverableCluster()}).Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	d := info.Discovery
	if d.Services != ReadComplete || d.Ingresses != ReadComplete || d.PDBs != ReadComplete {
		t.Errorf("a clean read reported %+v", d)
	}
	if len(info.LoadBalancers) != 2 {
		t.Errorf("load balancers = %d, want both the service and the ingress", len(info.LoadBalancers))
	}
	if len(info.Workloads) != 1 || !info.Workloads[0].PDBFound {
		t.Errorf("workloads = %+v, want the deployment with its budget", info.Workloads)
	}
}

func TestFailedReadIsRecordedAsFailed(t *testing.T) {
	for _, tc := range []struct {
		resource string
		get      func(Discovery) Completeness
	}{
		{"services", func(d Discovery) Completeness { return d.Services }},
		{"ingresses", func(d Discovery) Completeness { return d.Ingresses }},
		{"poddisruptionbudgets", func(d Discovery) Completeness { return d.PDBs }},
		{"persistentvolumeclaims", func(d Discovery) Completeness { return d.PVCs }},
		{"persistentvolumes", func(d Discovery) Completeness { return d.PVs }},
		{"replicasets", func(d Discovery) Completeness { return d.ReplicaSets }},
	} {
		t.Run(tc.resource, func(t *testing.T) {
			c := discoverableCluster()
			failEveryList(c, tc.resource)
			info, err := (&Collector{client: c}).Collect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if got := tc.get(info.Discovery); got != ReadFailed {
				t.Errorf("%s = %q, want %q", tc.resource, got, ReadFailed)
			}
			if got := tc.get(info.Discovery); got.Established() {
				t.Errorf("%s was established despite failing", tc.resource)
			}
		})
	}
}

// A read that failed after some pages keeps what it read and says it is
// partial: the data stays usable, and what is missing is not absent.
func TestPartialPaginationIsRecordedAsPartial(t *testing.T) {
	t.Run("services", func(t *testing.T) {
		c := discoverableCluster()
		failAfterFirstPage(c, "services", &corev1.ServiceList{
			ListMeta: metav1.ListMeta{Continue: "token"},
			Items: []corev1.Service{{
				ObjectMeta: metav1.ObjectMeta{Name: "page1", Namespace: "prod"},
				Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer},
				Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{
					Ingress: []corev1.LoadBalancerIngress{{Hostname: "page1.example.invalid"}}}},
			}},
		})
		info, err := (&Collector{client: c}).Collect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Discovery.Services; got != ReadPartial {
			t.Errorf("services = %q, want %q", got, ReadPartial)
		}
		var kept bool
		for _, lb := range info.LoadBalancers {
			if lb.Hostname == "page1.example.invalid" {
				kept = true
			}
		}
		if !kept {
			t.Error("the page that was read was discarded; a partial read must stay usable")
		}
		if info.Discovery.LoadBalancersEstablished() {
			t.Error("a partial service read still claimed complete load balancer discovery")
		}
	})

	t.Run("poddisruptionbudgets", func(t *testing.T) {
		minAvail := intstr.FromInt32(2)
		c := discoverableCluster()
		failAfterFirstPage(c, "poddisruptionbudgets", &policyv1.PodDisruptionBudgetList{
			ListMeta: metav1.ListMeta{Continue: "token"},
			Items: []policyv1.PodDisruptionBudget{{
				ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "prod"},
				Spec: policyv1.PodDisruptionBudgetSpec{MinAvailable: &minAvail,
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}}},
			}},
		})
		info, err := (&Collector{client: c}).Collect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Discovery.PDBs; got != ReadPartial {
			t.Errorf("pdbs = %q, want %q", got, ReadPartial)
		}
		if len(info.Workloads) != 1 || !info.Workloads[0].PDBFound {
			t.Error("the budget read on the first page was discarded")
		}
	})
}

// A claim read before the listing failed keeps its volume id, so its disk
// stays accounted for.
func TestPartialClaimReadKeepsWhatItRead(t *testing.T) {
	c := discoverableCluster()
	failAfterFirstPage(c, "persistentvolumeclaims", &corev1.PersistentVolumeClaimList{
		ListMeta: metav1.ListMeta{Continue: "token"},
		Items: []corev1.PersistentVolumeClaim{{
			ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "prod"},
			Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pv-1"},
			Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}},
	})
	info, err := (&Collector{client: c}).Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Discovery.PVCs; got != ReadPartial {
		t.Errorf("pvcs = %q, want %q", got, ReadPartial)
	}
	if info.Discovery.DisksEstablished() {
		t.Error("a partial claim read still claimed complete disk discovery")
	}
	if len(info.PVCs) != 1 || info.PVCs[0].CloudDiskID != "vol-0abc123" {
		t.Errorf("PVCs = %+v, want the claim read on the first page with its volume id", info.PVCs)
	}
}

// The volume listing is unpaged, so it has no partial state to report.
func TestVolumeReadIsCompleteOrFailed(t *testing.T) {
	info, err := (&Collector{client: discoverableCluster()}).Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.Discovery.PVs != ReadComplete {
		t.Errorf("pvs = %q on a clean read", info.Discovery.PVs)
	}

	c := discoverableCluster()
	failEveryList(c, "persistentvolumes")
	info, err = (&Collector{client: c}).Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.Discovery.PVs != ReadFailed {
		t.Errorf("pvs = %q, want %q", info.Discovery.PVs, ReadFailed)
	}
	// The claims are still read; what is lost is the id they match on.
	if len(info.PVCs) != 1 || info.PVCs[0].CloudDiskID != "" {
		t.Errorf("PVCs = %+v, want the claim with no volume id", info.PVCs)
	}
}

// Ownership resolved from a page that was read stays resolved; the failure
// costs only the guarantee that every owner was found.
func TestPartialOwnerIndexKeepsWhatItResolved(t *testing.T) {
	tru := true
	c := discoverableCluster()
	// A pod the first page resolves, so retention is observable.
	c.Tracker().Add(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "api-r-0", Namespace: "prod",
			OwnerReferences: []metav1.OwnerReference{
				{Kind: "ReplicaSet", Name: "api-r", Controller: &tru}}},
		Spec:   corev1.PodSpec{NodeName: "n1"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	})
	c.Tracker().Add(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}})
	failAfterFirstPage(c, "replicasets", &appsv1.ReplicaSetList{
		ListMeta: metav1.ListMeta{Continue: "token"},
		Items: []appsv1.ReplicaSet{{
			ObjectMeta: metav1.ObjectMeta{Name: "api-r", Namespace: "prod",
				OwnerReferences: []metav1.OwnerReference{
					{Kind: "Deployment", Name: "api", Controller: &tru}}},
		}},
	})
	info, err := (&Collector{client: c}).Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Discovery.ReplicaSets; got != ReadPartial {
		t.Errorf("replicasets = %q, want %q", got, ReadPartial)
	}
	if info.Discovery.ReplicaSets.Established() {
		t.Error("a partial owner index was reported as established")
	}
	var resolved bool
	for _, n := range info.Nodes {
		for _, p := range n.Pods {
			if p.Name == "api-r-0" && p.OwnerKind == "Deployment" && p.OwnerName == "api" {
				resolved = true
			}
		}
	}
	if !resolved {
		t.Error("ownership resolved from the page that was read was discarded")
	}
}

// A namespaced read cannot show a billed resource has no owner, and
// reconciliation compares against the whole bill.
func TestNamespacedDiscoveryEstablishesNothingForReconciliation(t *testing.T) {
	c := &Collector{client: discoverableCluster(), namespace: "prod"}
	info, err := c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	d := info.Discovery
	if d.Namespace != "prod" {
		t.Errorf("scope = %q, want the namespace it read", d.Namespace)
	}
	// Every listing completed, so only scope can withhold the verdict.
	if d.Services != ReadComplete || d.Ingresses != ReadComplete ||
		d.PVCs != ReadComplete || d.PVs != ReadComplete {
		t.Fatalf("the namespaced read did not complete: %+v", d)
	}
	if d.LoadBalancersEstablished() {
		t.Error("a namespaced read claimed complete load balancer discovery")
	}
	if d.DisksEstablished() {
		t.Error("a namespaced read claimed complete disk discovery")
	}
}

// Cluster-wide is the scope every reconciliation consumer collects at.
func TestClusterWideDiscoveryEstablishesReconciliation(t *testing.T) {
	info, err := (&Collector{client: discoverableCluster()}).Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.Discovery.Namespace != "" {
		t.Errorf("scope = %q, want cluster-wide", info.Discovery.Namespace)
	}
	if !info.Discovery.LoadBalancersEstablished() || !info.Discovery.DisksEstablished() {
		t.Errorf("a clean cluster-wide read established nothing: %+v", info.Discovery)
	}
}

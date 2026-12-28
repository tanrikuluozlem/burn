package collector

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/tanrikuluozlem/burn/internal/gitops"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
)

// The markers are the real ones, in the map upstream writes them to: a
// fixture that put them elsewhere would only test this package against itself.
const (
	trackingID    = "shop:apps/Deployment:prod/api"
	secretishLabe = "AKIAIOSFODNN7SYNTHETIC"
)

func syntheticPodSpec() corev1.PodSpec {
	return corev1.PodSpec{
		PriorityClassName: "high",
		Containers: []corev1.Container{{
			Name:  "api",
			Image: "registry.synthetic.invalid/private/api:1.0",
			Env: []corev1.EnvVar{
				{Name: "AWS_ACCESS_KEY_ID", Value: secretishLabe},
			},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("500m"),
					corev1.ResourceMemory: resource.MustParse("512Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
				},
			},
		}},
	}
}

// syntheticCluster has one workload of each kind, each carrying a different
// GitOps controller's markers.
func syntheticCluster(t *testing.T) *fake.Clientset {
	t.Helper()
	replicas := int32(3)

	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "api", Namespace: "prod",
			UID: "11111111-1111-1111-1111-111111111111", ResourceVersion: "4210",
			Labels: map[string]string{
				"app.kubernetes.io/instance": "shop",
				"team":                       "payments",
				"contact":                    "oncall@synthetic.invalid",
			},
			Annotations: map[string]string{
				"argocd.argoproj.io/tracking-id":                   trackingID,
				"kubectl.kubernetes.io/last-applied-configuration": `{"spec":{"template":{"spec":{"containers":[{"env":[{"value":"` + secretishLabe + `"}]}]}}}}`,
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "api"}},
				Spec:       syntheticPodSpec(),
			},
		},
	}

	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "db", Namespace: "prod",
			UID: "22222222-2222-2222-2222-222222222222", ResourceVersion: "4211",
			Labels: map[string]string{
				"kustomize.toolkit.fluxcd.io/name":      "apps",
				"kustomize.toolkit.fluxcd.io/namespace": "flux-system",
				"cost-centre":                           "CC-4471",
			},
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "db"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "db"}},
				Spec:       syntheticPodSpec(),
			},
		},
	}

	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "agent", Namespace: "kube-system",
			UID: "33333333-3333-3333-3333-333333333333", ResourceVersion: "4212",
			Labels: map[string]string{"app.kubernetes.io/managed-by": "Helm"},
			Annotations: map[string]string{
				"meta.helm.sh/release-name":      "cache",
				"meta.helm.sh/release-namespace": "prod",
			},
		},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "agent"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "agent"}},
				Spec:       syntheticPodSpec(),
			},
		},
		Status: appsv1.DaemonSetStatus{DesiredNumberScheduled: 2},
	}

	minAvailable := intstr.FromInt32(2)
	pdb := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "prod"},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable: &minAvailable,
			Selector:     &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}},
		},
	}

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "ip-10-0-0-1",
			Labels: map[string]string{"node.kubernetes.io/instance-type": "m5.large"},
		},
		Spec: corev1.NodeSpec{ProviderID: "aws:///eu-central-1a/i-0synthetic"},
		Status: corev1.NodeStatus{
			Capacity: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: resource.MustParse("8Gi"),
			},
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1900m"),
				corev1.ResourceMemory: resource.MustParse("7Gi"),
			},
		},
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "api-0", Namespace: "prod"},
		Spec:       corev1.PodSpec{NodeName: "ip-10-0-0-1", Containers: syntheticPodSpec().Containers},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}

	return fake.NewSimpleClientset(dep, sts, ds, pdb, node, pod)
}

// requests records what the client was asked for, so an added List is visible.
func requests(c *fake.Clientset) []string {
	var out []string
	for _, a := range c.Actions() {
		out = append(out, a.GetVerb()+" "+a.GetResource().Resource)
	}
	return out
}

func workloadByName(t *testing.T, info *ClusterInfo, name string) WorkloadInfo {
	t.Helper()
	for _, w := range info.Workloads {
		if w.Name == name {
			return w
		}
	}
	t.Fatalf("workload %q not collected", name)
	return WorkloadInfo{}
}

func collectBoth(t *testing.T) (plain, withMeta *ClusterInfo, plainReqs, metaReqs []string) {
	t.Helper()
	c1 := syntheticCluster(t)
	p, err := (&Collector{client: c1}).Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	c2 := syntheticCluster(t)
	m, err := (&Collector{client: c2}).CollectWithExecutionMetadata(context.Background())
	if err != nil {
		t.Fatalf("CollectWithExecutionMetadata: %v", err)
	}
	return p, m, requests(c1), requests(c2)
}

func TestCollectRecordsNoExecutionMetadata(t *testing.T) {
	plain, _, _, _ := collectBoth(t)
	if len(plain.Workloads) != 3 {
		t.Fatalf("collected %d workloads, want 3", len(plain.Workloads))
	}
	for _, w := range plain.Workloads {
		if w.UID != "" || w.ResourceVersion != "" {
			t.Errorf("%s %s/%s: identity recorded as uid %q, resourceVersion %q",
				w.Kind, w.Namespace, w.Name, w.UID, w.ResourceVersion)
		}
		if w.Labels != nil || w.Annotations != nil || w.Containers != nil {
			t.Errorf("%s %s/%s: execution metadata recorded: %v, %v, %v",
				w.Kind, w.Namespace, w.Name, w.Labels, w.Annotations, w.Containers)
		}
	}
}

func TestCollectWithExecutionMetadataRecordsIt(t *testing.T) {
	_, meta, _, _ := collectBoth(t)

	api := workloadByName(t, meta, "api")
	if api.UID != "11111111-1111-1111-1111-111111111111" || api.ResourceVersion != "4210" {
		t.Errorf("identity = %q at %q", api.UID, api.ResourceVersion)
	}
	if got := api.Annotations["argocd.argoproj.io/tracking-id"]; got != trackingID {
		t.Errorf("the Argo CD tracking id was not recorded: %q", got)
	}
	if len(api.Containers) != 1 || api.Containers[0].Name != "api" ||
		api.Containers[0].CPURequest != 500 || api.Containers[0].MemoryRequest != 536870912 {
		t.Errorf("containers = %+v", api.Containers)
	}

	db := workloadByName(t, meta, "db")
	if db.Labels["kustomize.toolkit.fluxcd.io/name"] != "apps" {
		t.Errorf("the Flux Kustomization labels were not recorded: %v", db.Labels)
	}
	agent := workloadByName(t, meta, "agent")
	if agent.Annotations["meta.helm.sh/release-name"] != "cache" ||
		agent.Labels["app.kubernetes.io/managed-by"] != "Helm" {
		t.Errorf("the Helm markers were not recorded: %v / %v", agent.Labels, agent.Annotations)
	}
}

// The fixture carries a team, a contact address, a cost centre and a
// last-applied-configuration holding a synthetic credential.
func TestCollectedMetadataExcludesEverythingOutsideTheAllowlists(t *testing.T) {
	_, meta, _, _ := collectBoth(t)
	allowedLabels, allowedAnnotations := map[string]bool{}, map[string]bool{}
	for _, k := range gitops.OwnershipLabels() {
		allowedLabels[k] = true
	}
	for _, k := range gitops.OwnershipAnnotations() {
		allowedAnnotations[k] = true
	}
	for _, w := range meta.Workloads {
		for k, v := range w.Labels {
			if !allowedLabels[k] {
				t.Errorf("%s recorded label %q outside the allowlist", w.Name, k)
			}
			if strings.Contains(v, secretishLabe) {
				t.Errorf("%s recorded a label carrying a credential", w.Name)
			}
		}
		for k, v := range w.Annotations {
			if !allowedAnnotations[k] {
				t.Errorf("%s recorded annotation %q outside the allowlist", w.Name, k)
			}
			if strings.Contains(v, secretishLabe) {
				t.Errorf("%s recorded an annotation carrying a credential", w.Name)
			}
		}
		for _, c := range w.Containers {
			if strings.Contains(c.Name, secretishLabe) {
				t.Errorf("%s recorded a container carrying a credential", w.Name)
			}
		}
	}
	// Deliberately not an ownership key.
	api := workloadByName(t, meta, "api")
	if _, ok := api.Annotations["kubectl.kubernetes.io/last-applied-configuration"]; ok {
		t.Error("last-applied-configuration was recorded; it embeds the whole pod spec")
	}
	for _, unwanted := range []string{"team", "contact"} {
		if _, ok := api.Labels[unwanted]; ok {
			t.Errorf("label %q was recorded", unwanted)
		}
	}
}

// The metadata comes from objects the existing List calls already returned.
func TestExecutionMetadataAddsNoKubernetesRequests(t *testing.T) {
	_, _, plainReqs, metaReqs := collectBoth(t)
	if !reflect.DeepEqual(plainReqs, metaReqs) {
		t.Errorf("requests differ:\n plain: %v\n  meta: %v", plainReqs, metaReqs)
	}
	if len(plainReqs) == 0 {
		t.Fatal("no requests recorded; the fixture is not exercising the client")
	}
}

// The golden was captured before execution metadata was gated, with the gated
// fields removed, so it is the behaviour Burn has always had.
func TestStableCollectionMatchesTheBaseline(t *testing.T) {
	want, err := os.ReadFile(filepath.Join("testdata", "stable_cluster.json"))
	if err != nil {
		t.Fatal(err)
	}
	plain, _, _, _ := collectBoth(t)
	var got, expected any
	raw, err := json.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(want, &expected); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, expected) {
		t.Errorf("stable collection drifted from the baseline\n got: %s\nwant: %s", raw, want)
	}
}

// serve shares one Collector across concurrent Slack requests, so the decision
// is request-scoped to stop one request changing what another collects.
func TestConcurrentCollectionDoesNotLeakMetadata(t *testing.T) {
	c := &Collector{client: syntheticCluster(t)}
	ctx := context.Background()

	const rounds = 24
	var wg sync.WaitGroup
	errs := make(chan error, rounds)
	for i := range rounds {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				info, err := c.Collect(ctx)
				if err != nil {
					errs <- err
					return
				}
				for _, w := range info.Workloads {
					if w.UID != "" || w.Labels != nil || w.Annotations != nil || w.Containers != nil {
						errs <- fmt.Errorf("Collect saw metadata from a concurrent agentic call: %s", w.Name)
						return
					}
				}
				return
			}
			info, err := c.CollectWithExecutionMetadata(ctx)
			if err != nil {
				errs <- err
				return
			}
			for _, w := range info.Workloads {
				if w.UID == "" {
					errs <- fmt.Errorf("agentic call lost metadata to a concurrent stable call: %s", w.Name)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// Fails if a marker is read from the wrong map.
func TestCollectedMarkersResolveToTheirController(t *testing.T) {
	_, meta, _, _ := collectBoth(t)
	for _, tc := range []struct{ workload, controller, app string }{
		{"api", "argocd", "shop"},
		{"db", "flux", "apps"},
		{"agent", "helm", "cache"},
	} {
		w := workloadByName(t, meta, tc.workload)
		got := gitops.ReadOwnership(w.Labels, w.Annotations,
			gitops.WorkloadKey{Namespace: w.Namespace, Kind: w.Kind, Name: w.Name})
		if got.Controller != tc.controller || got.Application != tc.app {
			t.Errorf("%s resolved to %+v, want %s/%s", tc.workload, got, tc.controller, tc.app)
		}
	}
}

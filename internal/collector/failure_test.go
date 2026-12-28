package collector

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// twoPodCluster is the smallest shape separating a measured pod from an
// unmeasured one: identical to the collector, so only Prometheus tells them apart.
func twoPodCluster() *fake.Clientset {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
		Status: corev1.NodeStatus{
			Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.1"}},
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
	objs := []runtime.Object{node}
	for _, name := range []string{"api-0", "api-1"} {
		objs = append(objs, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "prod"},
			Spec: corev1.PodSpec{
				NodeName: "node-a",
				Containers: []corev1.Container{{
					Name: "api",
					Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("500m"),
						corev1.ResourceMemory: resource.MustParse("512Mi"),
					}},
				}},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		})
	}
	return fake.NewSimpleClientset(objs...)
}

// Metrics are best effort, so a Prometheus failure does not stop collection.
// What must not survive is a usage figure for an unmeasured pod: unmeasured
// reads as idle, and idle is what rightsizing acts on. The statuses are the
// non-retryable ones; an exhausted retry reaches the same swallowed error.
func TestPrometheusFailureFabricatesNoUsage(t *testing.T) {
	for _, status := range []int{
		http.StatusUnauthorized,
		http.StatusNotFound,
		http.StatusBadRequest,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
		}))
		c := &Collector{client: twoPodCluster(), prometheus: NewPrometheusClient(srv.URL, "7d")}
		info, err := c.Collect(context.Background())
		srv.Close()
		if err != nil {
			t.Fatalf("status %d: collection failed outright: %v", status, err)
		}
		if len(info.Nodes) == 0 {
			t.Fatalf("status %d: no nodes collected", status)
		}
		for _, n := range info.Nodes {
			if n.CPUUsage != 0 || n.MemoryUsage != 0 {
				t.Errorf("status %d: node %s reports usage %v/%v with no metrics",
					status, n.Name, n.CPUUsage, n.MemoryUsage)
			}
			if len(n.Pods) == 0 {
				t.Errorf("status %d: node %s collected no pods", status, n.Name)
			}
			for _, p := range n.Pods {
				if p.CPUP95Available || p.MemP95Available {
					t.Errorf("status %d: pod %s claims p95 availability with no metrics", status, p.Name)
				}
				if p.CPUUsage != 0 || p.MemoryUsage != 0 {
					t.Errorf("status %d: pod %s reports usage %v/%v with no metrics",
						status, p.Name, p.CPUUsage, p.MemoryUsage)
				}
			}
		}
	}
}

// A measured zero and an unmeasured pod are both zero, so only the
// availability flag separates them. Driven through the real merge.
func TestMeasuredZeroIsDistinctFromUnmeasured(t *testing.T) {
	// Only api-0's cpu p95 is answered, and it is a measured zero.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		if !strings.Contains(q, "quantile") || !strings.Contains(q, "container_cpu") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[` +
			`{"metric":{"pod":"api-0","namespace":"prod"},"value":[0,"0"]}]}}`))
	}))
	defer srv.Close()

	c := &Collector{client: twoPodCluster(), prometheus: NewPrometheusClient(srv.URL, "7d")}
	info, err := c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var measured, unmeasured int
	for _, n := range info.Nodes {
		for _, p := range n.Pods {
			switch {
			case p.CPUP95Available:
				measured++
				if p.Name != "api-0" {
					t.Errorf("pod %s was not the one measured", p.Name)
				}
				if p.CPUP95Usage != 0 {
					t.Errorf("pod %s: p95 = %v, want the measured zero", p.Name, p.CPUP95Usage)
				}
			default:
				unmeasured++
			}
		}
	}
	if measured != 1 || unmeasured != 1 {
		t.Errorf("measured=%d unmeasured=%d, want one of each", measured, unmeasured)
	}
}

// A failed node or pod read stops collection: every figure downstream is a
// share of the whole, and part of a cluster is not the whole of it.
func TestKubernetesListFailureStopsCollection(t *testing.T) {
	for _, resource := range []string{"nodes", "pods"} {
		t.Run(resource, func(t *testing.T) {
			client := twoPodCluster()
			client.PrependReactor("list", resource,
				func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("synthetic API failure")
				})

			info, err := (&Collector{client: client}).Collect(context.Background())
			if err == nil {
				t.Fatalf("collection succeeded with %s unreadable: %+v", resource, info)
			}
			if info != nil {
				t.Error("a partial cluster was returned alongside the error")
			}
		})
	}
}

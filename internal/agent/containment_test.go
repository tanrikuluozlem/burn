package agent

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/tanrikuluozlem/burn/internal/collector"
	"github.com/tanrikuluozlem/burn/internal/plan"
)

// Execution metadata must never reach the model: the evidence document must
// not carry the fields and the projection must not name a path to them.
func TestExecutionMetadataNeverReachesTheModel(t *testing.T) {
	forbidden := []string{"uid", "resource_version", "resourceversion",
		"label", "annotation", "container"}

	t.Run("projection names no such path", func(t *testing.T) {
		for tool, paths := range modelFacingFields {
			for _, p := range paths {
				for _, bad := range forbidden {
					if strings.Contains(strings.ToLower(p), bad) {
						t.Errorf("%s projects %q, which could expose execution metadata", tool, p)
					}
				}
			}
		}
	})

	t.Run("workload evidence carries no such field", func(t *testing.T) {
		tp := reflect.TypeOf(workloadCandidate{})
		for i := range tp.NumField() {
			tag := strings.ToLower(tp.Field(i).Tag.Get("json"))
			for _, bad := range forbidden {
				if strings.Contains(tag, bad) {
					t.Errorf("workloadCandidate carries %q", tag)
				}
			}
		}
	})

	// The fields are in the struct the evidence is built from, so prove they do
	// not survive the build.
	t.Run("a collected workload loses its metadata in evidence", func(t *testing.T) {
		const marker = "SYNTHETICOWNERMARKER"
		info := &collector.ClusterInfo{Workloads: []collector.WorkloadInfo{{
			Name: "api", Namespace: "prod", Kind: "Deployment",
			UID:             marker,
			ResourceVersion: marker,
			Labels:          map[string]string{"app.kubernetes.io/instance": marker},
			Annotations:     map[string]string{"argocd.argoproj.io/tracking-id": marker},
			Containers:      []collector.ContainerSpec{{Name: marker, CPURequest: 500}},
		}}}
		ev := mustBuildWith(t, workloadReport(), info)
		encoded, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), marker) {
			t.Errorf("execution metadata reached the evidence document: %s", encoded)
		}
		if ev.Tool != plan.WorkloadsTool {
			t.Errorf("evidence tool = %q", ev.Tool)
		}
	})
}

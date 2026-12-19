package collector

import (
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// Synthetic. Stands in for the kind of value that must never be collected.
const syntheticSecretEnv = "AKIAIOSFODNN7SYNTHETIC"

func syntheticContainers() []corev1.Container {
	return []corev1.Container{
		{
			Name: "api",
			Env: []corev1.EnvVar{
				{Name: "AWS_ACCESS_KEY_ID", Value: syntheticSecretEnv},
				{Name: "DB_PASSWORD", ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{Key: "password"},
				}},
			},
			Image: "registry.synthetic.invalid/private/api:1.0",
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
		},
		{Name: "sidecar"},
	}
}

func TestExecutionMetadataRecordsEveryContainerResourceBlock(t *testing.T) {
	_, _, specs := executionMetadata(nil, nil, syntheticContainers())

	if len(specs) != 2 {
		t.Fatalf("recorded %d containers, want 2", len(specs))
	}
	api := specs[0]
	if api.Name != "api" {
		t.Errorf("container name = %q", api.Name)
	}
	for _, tc := range []struct {
		field string
		got   int64
		want  int64
	}{
		{"cpu request", api.CPURequest, 500},
		{"cpu limit", api.CPULimit, 1000},
		{"memory request", api.MemoryRequest, 512 * 1024 * 1024},
		{"memory limit", api.MemoryLimit, 1024 * 1024 * 1024},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %d, want %d", tc.field, tc.got, tc.want)
		}
	}

	// A container with no resource block is recorded at zero: a patch has to know
	// it exists.
	if specs[1].Name != "sidecar" || specs[1].CPURequest != 0 {
		t.Errorf("unspecified container = %+v", specs[1])
	}
}

func TestContainerSpecCannotCarrySensitiveFields(t *testing.T) {
	_, _, specs := executionMetadata(nil, nil, syntheticContainers())

	// An explicit allowlist rather than a count: the point is that nothing
	// from a container's environment, image, command or volumes can be added
	// without this failing, and a count alone would not say which field is new.
	allowed := map[string]bool{
		"Name": true, "CPURequest": true, "CPULimit": true,
		"MemoryRequest": true, "MemoryLimit": true,
		// Presence of each request, which is a boolean about a figure already
		// here and carries no author-supplied text.
		"CPURequestSet": true, "MemoryRequestSet": true,
	}
	var spec ContainerSpec
	got := reflectFieldNames(spec)
	for _, f := range got {
		if !allowed[f] {
			t.Errorf("ContainerSpec gained %q; it carries a name, four figures and their presence", f)
		}
	}
	if len(got) != len(allowed) {
		t.Errorf("ContainerSpec carries %v, want exactly %d allowlisted fields", got, len(allowed))
	}
	for _, s := range specs {
		if containsAny(s.Name, syntheticSecretEnv, "registry.synthetic.invalid", "password") {
			t.Errorf("a container name carried sensitive text: %q", s.Name)
		}
	}
}

func TestExecutionMetadataRecordsOnlyAllowlistedAnnotations(t *testing.T) {
	annotations := map[string]string{
		"kubectl.kubernetes.io/last-applied-configuration": `{"spec":{"template":{"spec":{"containers":[{"env":[{"name":"AWS_ACCESS_KEY_ID","value":"` + syntheticSecretEnv + `"}]}]}}}}`,
		"argocd.argoproj.io/tracking-id":                   "synthetic-app:apps/Deployment:prod/api",
		"deployment.kubernetes.io/revision":                "7",
		"mycompany.io/db-token":                            syntheticSecretEnv,
	}
	_, kept, _ := executionMetadata(nil, annotations, nil)

	if _, ok := kept["argocd.argoproj.io/tracking-id"]; !ok {
		t.Error("the ownership marker B5 reads was dropped")
	}
	for _, unwanted := range []string{
		"kubectl.kubernetes.io/last-applied-configuration",
		"deployment.kubernetes.io/revision",
		"mycompany.io/db-token",
	} {
		if _, ok := kept[unwanted]; ok {
			t.Errorf("%s was recorded; it is outside the allowlist", unwanted)
		}
	}
	for _, v := range kept {
		if containsAny(v, syntheticSecretEnv) {
			t.Errorf("a recorded annotation carried a credential: %q", v)
		}
	}
	if len(kept) != 1 {
		t.Errorf("recorded %d annotations, want only the allowlisted one", len(kept))
	}
}

func TestExecutionMetadataRecordsNothingWhenThereIsNothing(t *testing.T) {
	labels, annotations, specs := executionMetadata(nil, nil, nil)
	if labels != nil || annotations != nil || specs != nil {
		t.Errorf("empty input produced %v, %v, %v", labels, annotations, specs)
	}
	noneLabels, noneAllowed, _ := executionMetadata(
		map[string]string{"team": "payments"},
		map[string]string{
			"kubectl.kubernetes.io/last-applied-configuration": "{}",
			"mycompany.io/db-token":                            "secret",
		}, nil)
	if noneAllowed != nil || noneLabels != nil {
		t.Errorf("metadata with nothing allowlisted produced %v, %v, want nil", noneLabels, noneAllowed)
	}
}

func TestExecutionMetadataCopiesRatherThanAliases(t *testing.T) {
	source := map[string]string{"app.kubernetes.io/instance": "api"}
	labels, _, _ := executionMetadata(source, nil, nil)
	source["app.kubernetes.io/instance"] = "changed"
	if labels["app.kubernetes.io/instance"] != "api" {
		t.Error("the recorded labels alias the caller's map")
	}
}

// Labels get the same treatment. A label value is capped at 63 characters:
// too short for a bulk secret, long enough to name a person or a team.
func TestExecutionMetadataRecordsOnlyAllowlistedLabels(t *testing.T) {
	labels := map[string]string{
		"app.kubernetes.io/instance":       "synthetic-app",
		"kustomize.toolkit.fluxcd.io/name": "apps",
		"team":                             "payments",
		"contact":                          "oncall@synthetic.invalid",
		"mycompany.io/db-token":            syntheticSecretEnv,
	}
	kept, _, _ := executionMetadata(labels, nil, nil)

	for _, want := range []string{"app.kubernetes.io/instance", "kustomize.toolkit.fluxcd.io/name"} {
		if _, ok := kept[want]; !ok {
			t.Errorf("the ownership marker %s was dropped", want)
		}
	}
	for _, unwanted := range []string{"team", "contact", "mycompany.io/db-token"} {
		if _, ok := kept[unwanted]; ok {
			t.Errorf("%s was recorded; it is outside the allowlist", unwanted)
		}
	}
	if len(kept) != 2 {
		t.Errorf("recorded %d labels, want only the two allowlisted ones", len(kept))
	}
}

func containsAny(s string, needles ...string) bool {
	for _, n := range needles {
		if n != "" && len(s) >= len(n) && indexOfSubstring(s, n) >= 0 {
			return true
		}
	}
	return false
}

func indexOfSubstring(haystack, needle string) int {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}

func reflectFieldNames(v any) []string {
	t := reflect.TypeOf(v)
	out := make([]string, 0, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		out = append(out, t.Field(i).Name)
	}
	return out
}

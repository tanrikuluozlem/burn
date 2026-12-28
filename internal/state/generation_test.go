package state

import (
	"encoding/json"
	"strings"
	"testing"
)

func ref(generation int64) TargetRef {
	return TargetRef{Kind: "Deployment", Namespace: "prod", Name: "api",
		UID: "uid-1", ResourceVersion: "80021", Generation: generation}
}

// The resource version moves whenever anything about the object is written,
// status included. The desired state is what a plan is about.
func TestSameDesiredStateIgnoresTheResourceVersion(t *testing.T) {
	recorded := ref(4)
	now := ref(4)
	now.ResourceVersion = "99999"
	if err := recorded.SameDesiredState(now); err != nil {
		t.Errorf("a status write invalidated the run: %v", err)
	}
	// Unchanged still answers the stricter question it always answered.
	if recorded.Unchanged(now) {
		t.Error("Unchanged reported two different object versions as identical")
	}
}

func TestSameDesiredStateRefusals(t *testing.T) {
	replaced := ref(4)
	replaced.UID = "uid-2"

	recorded := ref(4)
	for _, tc := range []struct {
		name string
		now  TargetRef
		says string
	}{
		{"replaced object", replaced, "it was replaced"},
		{"desired state moved", ref(5), "generation 4 became 5"},
		{"nothing reported now", ref(0), "reports no generation now"},
	} {
		err := recorded.SameDesiredState(tc.now)
		if err == nil {
			t.Errorf("%s: accepted", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

// A record written before Burn recorded a generation carries no desired-state
// evidence, and it cannot be reconstructed after the fact.
func TestSameDesiredStateFailsClosedWithoutRecordedEvidence(t *testing.T) {
	err := ref(0).SameDesiredState(ref(4))
	if err == nil {
		t.Fatal("a record with no generation was accepted")
	}
	if !strings.Contains(err.Error(), "predates the desired-state check") {
		t.Errorf("the refusal does not say why: %v", err)
	}
}

// Generation is omitempty so a record written before the field existed still
// decodes, and stays inspectable, reconcilable and recoverable.
func TestARecordWithoutAGenerationStillDecodes(t *testing.T) {
	const older = `{"kind":"Deployment","namespace":"prod","name":"api",
		"uid":"uid-1","resource_version":"80021"}`
	var got TargetRef
	if err := json.Unmarshal([]byte(older), &got); err != nil {
		t.Fatalf("an older target no longer decodes: %v", err)
	}
	if got.UID != "uid-1" || got.ResourceVersion != "80021" {
		t.Errorf("target = %+v", got)
	}
	if got.Generation != 0 {
		t.Errorf("generation = %d, want zero for absent", got.Generation)
	}
	// Still a valid record for inspection; only execution is refused.
	if err := got.Validate(); err != nil {
		t.Errorf("an older target is no longer inspectable: %v", err)
	}
	if err := got.SameDesiredState(ref(4)); err == nil {
		t.Error("an older target was accepted for execution")
	}
}

// A target that was never given a generation round-trips without inventing one.
func TestEncodingOmitsAnAbsentGeneration(t *testing.T) {
	raw, err := json.Marshal(TargetRef{Kind: "Deployment", Namespace: "prod",
		Name: "api", UID: "uid-1", ResourceVersion: "80021"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "generation") {
		t.Errorf("an absent generation was written out: %s", raw)
	}
}

func requests(cpu, mem string) ContainerRequests {
	c := ContainerRequests{Name: "api"}
	if cpu != "" {
		c.CPU = ResourceValue{Present: true, Quantity: cpu}
	}
	if mem != "" {
		c.Mem = ResourceValue{Present: true, Quantity: mem}
	}
	return c
}

// recorded is a container that set both requests, as discovery records one.
func recorded(cpu, mem int64) ContainerState {
	return ContainerState{Name: "api", CPURequest: cpu, MemoryRequest: mem,
		Presence: &RequestPresence{CPU: true, Memory: true}}
}

// "2" and "2000m" are one request written two ways; admission may rewrite one
// into the other, and that is not the workload changing.
func TestMatchesLiveAcceptsEquivalentSpellings(t *testing.T) {
	c := recorded(2000, 4<<30)
	for _, live := range []ContainerRequests{
		requests("2", "4Gi"),
		requests("2000m", "4096Mi"),
		requests("2000m", "4294967296"),
	} {
		if err := c.MatchesLive(live); err != nil {
			t.Errorf("%+v was refused: %v", live, err)
		}
	}
}

func TestMatchesLiveRefusesAChangedWorkload(t *testing.T) {
	c := recorded(2000, 4<<30)
	for name, live := range map[string]ContainerRequests{
		"the cpu request changed":    requests("1", "4Gi"),
		"the memory request changed": requests("2", "8Gi"),
		"another container":          {Name: "sidecar"},
	} {
		if err := c.MatchesLive(live); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A request that was absent and is now explicitly zero is a changed manifest,
// not an unchanged figure. Both arrive as zero in millicores and bytes, so
// only the recorded presence can tell them apart.
func TestMatchesLiveSeparatesAbsenceFromZero(t *testing.T) {
	absentCPU := ContainerState{Name: "api", CPURequest: 0, MemoryRequest: 4 << 30,
		Presence: &RequestPresence{CPU: false, Memory: true}}
	zeroCPU := ContainerState{Name: "api", CPURequest: 0, MemoryRequest: 4 << 30,
		Presence: &RequestPresence{CPU: true, Memory: true}}

	// Unchanged in each direction.
	if err := absentCPU.MatchesLive(requests("", "4Gi")); err != nil {
		t.Errorf("an unset request that is still unset was refused: %v", err)
	}
	if err := zeroCPU.MatchesLive(requests("0", "4Gi")); err != nil {
		t.Errorf("an explicit zero that is still an explicit zero was refused: %v", err)
	}

	// Absence to explicit zero.
	err := absentCPU.MatchesLive(requests("0", "4Gi"))
	if err == nil {
		t.Error("absent -> explicit zero was accepted")
	} else if !strings.Contains(err.Error(), "did not set the cpu request") {
		t.Errorf("the refusal does not say what changed: %v", err)
	}

	// Explicit zero to absence.
	err = zeroCPU.MatchesLive(requests("", "4Gi"))
	if err == nil {
		t.Error("explicit zero -> absent was accepted")
	} else if !strings.Contains(err.Error(), "set the cpu request") {
		t.Errorf("the refusal does not say what changed: %v", err)
	}
}

// Presence is tracked per resource: cpu changing must not be masked by memory
// being unchanged, or the reverse.
func TestMatchesLiveTracksEachResourceIndependently(t *testing.T) {
	c := ContainerState{Name: "api", CPURequest: 2000, MemoryRequest: 0,
		Presence: &RequestPresence{CPU: true, Memory: false}}

	if err := c.MatchesLive(requests("2", "")); err != nil {
		t.Errorf("cpu set and memory unset was refused: %v", err)
	}
	if err := c.MatchesLive(requests("2", "0")); err == nil {
		t.Error("memory appearing was accepted")
	}
	if err := c.MatchesLive(requests("", "")); err == nil {
		t.Error("cpu disappearing was accepted")
	}
}

// A record written before presence was recorded cannot say what the container
// set. It must fail closed rather than have its history guessed at.
func TestMatchesLiveFailsClosedWithoutPresenceEvidence(t *testing.T) {
	older := ContainerState{Name: "api", CPURequest: 2000, MemoryRequest: 4 << 30}
	err := older.MatchesLive(requests("2", "4Gi"))
	if err == nil {
		t.Fatal("a record with no presence evidence was accepted")
	}
	if !strings.Contains(err.Error(), "recorded before request presence was") {
		t.Errorf("the refusal does not say why: %v", err)
	}
}

// Presence is omitempty, so an older record still decodes and stays readable.
func TestAContainerStateWithoutPresenceStillDecodes(t *testing.T) {
	const older = `{"name":"api","cpu_request_millicores":2000,
		"memory_request_bytes":4294967296}`
	var got ContainerState
	if err := json.Unmarshal([]byte(older), &got); err != nil {
		t.Fatalf("an older container state no longer decodes: %v", err)
	}
	if got.Name != "api" || got.CPURequest != 2000 {
		t.Errorf("container = %+v", got)
	}
	if got.Presence != nil {
		t.Errorf("presence was invented: %+v", got.Presence)
	}
}

// A container state that was never given presence round-trips without one.
func TestEncodingOmitsAbsentPresence(t *testing.T) {
	raw, err := json.Marshal(ContainerState{Name: "api", CPURequest: 2000})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "request_presence") {
		t.Errorf("an absent presence was written out: %s", raw)
	}
}

// A quantity the cluster reports that cannot be read is not a match.
func TestMatchesLiveRefusesAnUnreadableQuantity(t *testing.T) {
	c := ContainerState{Name: "api", CPURequest: 2000,
		Presence: &RequestPresence{CPU: true}}
	err := c.MatchesLive(ContainerRequests{Name: "api",
		CPU: ResourceValue{Present: true, Quantity: "two cores"}})
	if err == nil {
		t.Fatal("an unreadable quantity was accepted")
	}
	if !strings.Contains(err.Error(), "cannot be read as a quantity") {
		t.Errorf("%v", err)
	}
}

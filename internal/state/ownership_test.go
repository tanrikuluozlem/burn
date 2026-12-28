package state

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func owned(controller, application string) *OwnershipRef {
	return &OwnershipRef{Controller: controller, Application: application}
}

// The cluster saying the same thing it said before is the only case that
// proceeds. Everything else is a change Burn does not resolve on its own.
func TestOwnershipMatchesOnlyWhenUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name     string
		recorded *OwnershipRef
		now      OwnershipRef
		says     string // empty: must be accepted
	}{
		{name: "unchanged, managed",
			recorded: owned("argocd", "shop"), now: OwnershipRef{Controller: "argocd", Application: "shop"}},
		{name: "unchanged, nobody claims it",
			recorded: &OwnershipRef{}, now: OwnershipRef{}},
		{name: "the application changed",
			recorded: owned("argocd", "shop"), now: OwnershipRef{Controller: "argocd", Application: "other"},
			says: "a change of manager"},
		{name: "the controller changed",
			recorded: owned("argocd", "shop"), now: OwnershipRef{Controller: "helm", Application: "shop"},
			says: "a change of manager"},
		{name: "markers were added",
			recorded: &OwnershipRef{}, now: OwnershipRef{Controller: "argocd", Application: "shop"},
			says: "a change of manager"},
		{name: "markers were removed",
			recorded: owned("argocd", "shop"), now: OwnershipRef{},
			says: "a change of manager"},
		{name: "two controllers claim it now",
			recorded: owned("argocd", "shop"), now: OwnershipRef{Conflicted: true},
			says: "more than one controller"},
		{name: "two controllers already claimed it",
			recorded: &OwnershipRef{Conflicted: true}, now: OwnershipRef{Conflicted: true},
			says: "more than one controller"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.recorded.Matches(tc.now)
			if tc.says == "" {
				if err != nil {
					t.Errorf("refused: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("accepted")
			}
			if !strings.Contains(err.Error(), tc.says) {
				t.Errorf("the refusal does not say why: %v", err)
			}
		})
	}
}

// A workload nobody manages is legitimate. It must not be refused for having
// no markers, only for the answer changing.
func TestAnUnmanagedWorkloadIsNotRefusedForLackingMarkers(t *testing.T) {
	if err := (&OwnershipRef{}).Matches(OwnershipRef{}); err != nil {
		t.Errorf("an unmanaged workload was refused: %v", err)
	}
}

// A record written before ownership was recorded cannot rule out a change of
// manager since. Asking the cluster now answers a different question.
func TestOwnershipFailsClosedWithoutRecordedEvidence(t *testing.T) {
	var none *OwnershipRef
	err := none.Matches(OwnershipRef{Controller: "argocd", Application: "shop"})
	if err == nil {
		t.Fatal("a record with no ownership evidence was accepted")
	}
	if !strings.Contains(err.Error(), "before the cluster's ownership markers were") {
		t.Errorf("the refusal does not say why: %v", err)
	}
	// Even when the cluster now reports nothing, absence of evidence is not
	// evidence that nothing changed.
	if err := none.Matches(OwnershipRef{}); err == nil {
		t.Error("a record with no ownership evidence was accepted against an empty reading")
	}
}

// Ownership is omitempty, so a record written before it existed still decodes.
func TestARunWithoutOwnershipStillDecodes(t *testing.T) {
	const older = `{"schema_version":5,"id":"abc","ownership":null}`
	var got struct {
		Ownership *OwnershipRef `json:"ownership"`
	}
	if err := json.Unmarshal([]byte(older), &got); err != nil {
		t.Fatal(err)
	}
	if got.Ownership != nil {
		t.Errorf("ownership was invented: %+v", got.Ownership)
	}
}

// What a refusal prints has to name both readings, or an operator cannot see
// what changed.
func TestOwnershipRefReadsBack(t *testing.T) {
	for _, tc := range []struct {
		ref  OwnershipRef
		want string
	}{
		{OwnershipRef{}, "nothing"},
		{OwnershipRef{Application: "shop"}, "application shop"},
		{OwnershipRef{Controller: "argocd", Application: "shop"}, "argocd application shop"},
		{OwnershipRef{Controller: "flux"}, "flux"},
		{OwnershipRef{Conflicted: true}, "claimed by more than one controller"},
	} {
		if got := tc.ref.String(); got != tc.want {
			t.Errorf("%+v reads as %q, want %q", tc.ref, got, tc.want)
		}
	}
}

// The discovery evidence forward execution is gated on is fixed when the run
// is recorded. A caller holding an update must not be able to make a run
// dispatchable by rewriting what the investigation saw.
func TestRecordedDiscoveryEvidenceCannotBeRewritten(t *testing.T) {
	for name, change := range map[string]func(*Run){
		"ownership replaced": func(r *Run) {
			r.Ownership = &OwnershipRef{Controller: "helm", Application: "something-else"}
		},
		"ownership removed": func(r *Run) { r.Ownership = nil },
		"request presence flipped": func(r *Run) {
			r.PreState[0].Presence = &RequestPresence{CPU: false, Memory: true}
		},
		"request presence removed":   func(r *Run) { r.PreState[0].Presence = nil },
		"a recorded request changed": func(r *Run) { r.PreState[0].CPURequest = 99999 },
		"a container added": func(r *Run) {
			r.PreState = append(r.PreState, ContainerState{Name: "sidecar"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			r := newSyntheticRun(t)
			r.Ownership = &OwnershipRef{Controller: "argocd", Application: "shop"}
			r.PreState[0].Presence = &RequestPresence{CPU: true, Memory: true}
			if err := s.Create(r); err != nil {
				t.Fatal(err)
			}

			if _, err := s.Update(r.ID, func(run *Run) error {
				change(run)
				return nil
			}); !errors.Is(err, ErrImmutable) {
				t.Fatalf("err = %v, want %v", err, ErrImmutable)
			}

			// The refusal leaves the record as it was.
			back, err := s.Load(r.ID)
			if err != nil {
				t.Fatal(err)
			}
			if back.Ownership == nil || back.Ownership.Application != "shop" {
				t.Errorf("ownership = %+v", back.Ownership)
			}
			if len(back.PreState) != 1 || back.PreState[0].CPURequest != r.PreState[0].CPURequest {
				t.Errorf("pre-state = %+v", back.PreState)
			}
			if back.PreState[0].Presence == nil || !back.PreState[0].Presence.CPU {
				t.Errorf("presence = %+v", back.PreState[0].Presence)
			}
		})
	}
}

// A record written before ownership and presence existed must stay updatable,
// or historical runs could not be reconciled or settled. What is refused is a
// change, and nil to nil is not one.
func TestARecordWithoutDiscoveryEvidenceStaysUpdatable(t *testing.T) {
	s := newStore(t)
	r := newSyntheticRun(t)
	r.Ownership = nil
	r.PreState[0].Presence = nil
	if err := s.Create(r); err != nil {
		t.Fatal(err)
	}

	back, err := s.Update(r.ID, func(run *Run) error {
		return run.To(PhaseAbandoned, run.CreatedAt, "withdrawn")
	})
	if err != nil {
		t.Fatalf("an older record could not be updated: %v", err)
	}
	if back.Phase != PhaseAbandoned {
		t.Errorf("phase = %s", back.Phase)
	}
	if back.Ownership != nil || back.PreState[0].Presence != nil {
		t.Error("the update invented evidence the record never carried")
	}

	// And it still cannot be given the evidence after the fact.
	if _, err := s.Update(r.ID, func(run *Run) error {
		run.Ownership = &OwnershipRef{Application: "shop"}
		return nil
	}); !errors.Is(err, ErrImmutable) {
		t.Errorf("err = %v, want %v", err, ErrImmutable)
	}
}

// Every mutating path goes through apply, so the invariant holds for all of
// them. Asserted on more than one writer, because a future path that bypassed
// apply would otherwise only be caught by whichever one a test happened to use.
func TestDiscoveryEvidenceIsFixedOnEveryWriterPath(t *testing.T) {
	s := newStoreAtRoot(t, t.TempDir())
	// Seeded at creation, which is the only point the evidence may be set.
	r := newSyntheticRun(t)
	r.Ownership = &OwnershipRef{Controller: "argocd", Application: "shop"}
	r.PreState[0].Presence = &RequestPresence{CPU: true, Memory: true}
	grantApproval(t, r)
	if err := r.Approval.Bind("digest-1"); err != nil {
		t.Fatal(err)
	}
	if err := r.To(PhaseApproved, at(), "approved"); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(r); err != nil {
		t.Fatal(err)
	}
	claimID, _ := claimed(t, s, r)

	corrupt := func(run *Run) error {
		run.Ownership = &OwnershipRef{Controller: "helm", Application: "attacker"}
		run.PreState[0].Presence = &RequestPresence{CPU: false, Memory: false}
		return nil
	}

	t.Run("Update", func(t *testing.T) {
		if _, err := s.Update(r.ID, corrupt); !errors.Is(err, ErrImmutable) {
			t.Errorf("Update = %v, want %v", err, ErrImmutable)
		}
	})
	t.Run("UpdateOwned", func(t *testing.T) {
		if _, err := s.UpdateOwned(r.ID, claimID, corrupt); !errors.Is(err, ErrImmutable) {
			t.Errorf("UpdateOwned = %v, want %v", err, ErrImmutable)
		}
	})

	back, err := s.Load(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if back.Ownership == nil || back.Ownership.Application != "shop" {
		t.Errorf("ownership on disk = %+v", back.Ownership)
	}
	if back.PreState[0].Presence == nil || !back.PreState[0].Presence.CPU {
		t.Errorf("presence on disk = %+v", back.PreState[0].Presence)
	}
}

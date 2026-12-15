package execute

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/tanrikuluozlem/burn/internal/state"
)

func TestIncompleteSuccessResponseIsNotADispatch(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*PullRequest)
		says string
	}{
		{"no repository", func(p *PullRequest) { p.RepoURL = "" }, "carries no repository"},
		{"no base", func(p *PullRequest) { p.Base = "" }, "carries no base branch"},
		{"no head commit", func(p *PullRequest) { p.HeadSHA = "" }, "carries no commit identity"},
		{"another repository", func(p *PullRequest) { p.RepoURL = "https://git.attacker.invalid/evil" },
			"the pull request is in"},
		{"a contradictory commit", func(p *PullRequest) { p.HeadSHA = "commit-somewhere-else" },
			"but this dispatch wrote"},
	} {
		store := newStore(t)
		r, pf := approved(t, store, preState())
		s, pr := newStub(t, manifest)
		s.badPR = tc.set

		_, err := Dispatch(context.Background(), pr, store, pf, clk)
		if !errors.Is(err, ErrAmbiguousOutcome) {
			t.Errorf("%s: Dispatch = %v, want an ambiguous outcome", tc.name, err)
			continue
		}
		if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
		back, lerr := store.Load(r.ID)
		if lerr != nil {
			t.Fatalf("%s: %v", tc.name, lerr)
		}
		// Recoverable, not successful: the claim and the earlier steps stand,
		// the run has not moved, and no pull request is recorded.
		switch {
		case !back.Operation.Claimed():
			t.Errorf("%s: the claim did not survive", tc.name)
		case back.Phase != state.PhaseApproved:
			t.Errorf("%s: phase = %q", tc.name, back.Phase)
		case back.Operation.PRURL != "" || back.Operation.PRNumber != 0:
			t.Errorf("%s: a pull request was recorded anyway: %+v", tc.name, back.Operation)
		case !back.Operation.Did(state.StepCommit):
			t.Errorf("%s: the commit that landed was forgotten", tc.name)
		}
	}
}

func TestMatchingContentWithUnrelatedFilesIsNotVerified(t *testing.T) {
	r, store, s, pr := dispatched(t)
	// The content at the head commit is untouched: it is the authorized
	// change. Only the request's scope is wrong.
	s.mutatePR(r.Operation.Authorized.Head, func(p *PullRequest) {
		p.Files = []string{"apps/api.json", "infra/secrets.json"}
	})

	res := reconcile(t, pr, store, r.ID)
	if res.Finding != FindingForeign {
		t.Fatalf("finding = %q: %s", res.Finding, res.Detail)
	}
	if !strings.Contains(res.Detail, "does not authorize") {
		t.Errorf("detail = %q", res.Detail)
	}
}

func TestClosedUnmergedIsNotAttributedBeforeOwnership(t *testing.T) {
	for _, tc := range []struct {
		name   string
		break_ func(*stub, string)
		says   string
	}{
		{"carrying unauthorized content", func(s *stub, head string) {
			s.setContentAt(s.headOf(head), strings.Replace(manifest, `"cpu": "2"`, `"cpu": "7"`, 1))
		}, "not this operation's change"},
		{"on an unrelated history", func(s *stub, head string) {
			s.detach(s.headOf(head), "commit-unrelated")
		}, "does not descend"},
	} {
		r, store, s, pr := dispatched(t)
		head := r.Operation.Authorized.Head
		s.mutatePR(head, func(p *PullRequest) { p.Closed = true })
		tc.break_(s, head)

		res := reconcile(t, pr, store, r.ID)
		if res.Finding != FindingConflicting {
			t.Errorf("%s: finding = %q (%s)", tc.name, res.Finding, res.Detail)
			continue
		}
		if !strings.Contains(res.Detail, tc.says) {
			t.Errorf("%s: detail = %q", tc.name, res.Detail)
		}
	}
}

func TestObservationIsRefusedWhenProgressMovedWithinTheStatus(t *testing.T) {
	r, store, _, pr := claimedOnly(t, "pr")
	claim := r.Operation.Authorized.ClaimID
	if !r.Operation.Claimed() {
		t.Fatalf("the fixture is %q", r.Operation.Status)
	}
	wasRevision := r.Operation.Revision

	g := gated{Provider: pr, entered: make(chan struct{}), release: make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		_, err := Reconcile(context.Background(), g, store, r.ID, clk)
		done <- err
	}()

	// The observation has read the record. The owner now records more
	// progress without the status changing, which is the case a claim id and
	// a status cannot see between them.
	<-g.entered
	moved, err := store.UpdateOwned(r.ID, claim, func(run *state.Run) error {
		run.Operation.Recovery = "the owner looked again"
		return nil
	})
	if err != nil {
		t.Fatalf("the owner could not record progress: %v", err)
	}
	if moved.Operation.Status != state.OperationClaimed {
		t.Fatalf("the fixture moved the status to %q; the point is that it does not",
			moved.Operation.Status)
	}
	if moved.Operation.Revision == wasRevision {
		t.Fatalf("progress moved and the revision did not: %d", moved.Operation.Revision)
	}
	close(g.release)

	if err := <-done; !errors.Is(err, state.ErrStaleObservation) {
		t.Fatalf("Reconcile = %v, want a stale observation", err)
	}
	back, lerr := store.Load(r.ID)
	if lerr != nil {
		t.Fatal(lerr)
	}
	if back.Operation.Observed != nil {
		t.Errorf("a stale observation was recorded: %+v", back.Operation.Observed)
	}
	if back.Operation.Recovery != "the owner looked again" {
		t.Errorf("the owner's progress was overwritten: %q", back.Operation.Recovery)
	}
}

// The store refuses to persist a content identity that is not 64 hex
// characters, so reconciliation cannot meet a short one through the real
// boundary. This asserts the formatter is safe anyway: a message about a
// malformed record must not be the thing that panics.

func TestAbbreviatingAHashNeverPanics(t *testing.T) {
	full := strings.Repeat("a", 64)
	for _, tc := range []struct{ in, want string }{
		{"", "(none)"},
		{"abc", "abc"},
		{strings.Repeat("b", 16), strings.Repeat("b", 16)},
		{full, strings.Repeat("a", 16) + "..."},
	} {
		if got := short(tc.in); got != tc.want {
			t.Errorf("short(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

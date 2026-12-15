package github

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/tanrikuluozlem/burn/internal/execute"
)

// Active restrictions are not exclusive isolation. These tests separate the
// two facts and pin the gate to the second one.

func rules(types ...string) []map[string]any {
	out := []map[string]any{}
	for _, t := range types {
		// The documented entry carries `type` and an optional `parameters`,
		// and nothing identifying the ruleset it came from, which is why the
		// gate reasons about rulesets separately.
		out = append(out, map[string]any{"type": t, "parameters": map[string]any{}})
	}
	return out
}

const selfID = 4242

func selfActor(mode string) map[string]any {
	return map[string]any{"actor_id": selfID, "actor_type": "User", "bypass_mode": mode}
}

func isolationFixture(t *testing.T, active []string, sets []map[string]any, who any) *fixture {
	t.Helper()
	f := newFixture(t)
	f.json("/repos/org/infra/rules/branches/burn/run-1", 200, rules(active...))
	if who == nil {
		f.json("/user", 403, map[string]string{"message": "forbidden"})
	} else {
		f.json("/user", 200, who)
	}
	if sets == nil {
		f.json("/repos/org/infra/rulesets", 500, map[string]string{"message": "boom"})
	} else {
		f.json("/repos/org/infra/rulesets", 200, sets)
	}
	return f
}

func burnRuleset(bypass []map[string]any, visible bool) map[string]any {
	set := map[string]any{
		"id": 7, "name": "burn operation branches", "target": "branch",
		"source_type": "Repository", "source": "org/infra", "enforcement": "active",
		"current_user_can_bypass": "always",
	}
	if visible {
		set["bypass_actors"] = bypass
	}
	return set
}

var allFour = []string{"creation", "update", "deletion", "non_fast_forward"}

func me() map[string]any {
	return map[string]any{"id": selfID, "login": "burn-bot", "type": "User"}
}

func TestRestrictedIsNotTheSameAnswerAsExclusive(t *testing.T) {
	// Restricted, but the bypass list is withheld: this is what an ordinary
	// execution credential sees, because bypass_actors is returned only to a
	// credential with write access to the ruleset.
	f := isolationFixture(t, allFour,
		[]map[string]any{burnRuleset(nil, false)}, me())

	got, err := f.provider().CheckWriterIsolation(context.Background(),
		"https://github.com/org/infra", "burn/run-1")
	if err != nil {
		t.Fatalf("CheckWriterIsolation: %v", err)
	}
	switch {
	case !got.Restricted():
		t.Fatalf("the four restrictions were not seen: missing %v", got.Missing)
	case got.Exclusive():
		t.Fatal("a withheld bypass list was read as exclusive isolation")
	case len(got.Unestablished) == 0:
		t.Fatal("nothing was recorded as unestablished")
	}
	if !strings.Contains(strings.Join(got.Unestablished, " "), "write access to the ruleset") {
		t.Errorf("unestablished = %v", got.Unestablished)
	}
}

func TestExclusiveIsolationIsEstablishedWhenTheEvidenceIsThere(t *testing.T) {
	f := isolationFixture(t, append(allFour, "required_linear_history"),
		[]map[string]any{burnRuleset([]map[string]any{selfActor("always")}, true)}, me())

	got, err := f.provider().CheckWriterIsolation(context.Background(),
		"https://github.com/org/infra", "burn/run-1")
	if err != nil {
		t.Fatalf("CheckWriterIsolation: %v", err)
	}
	switch {
	case !got.Restricted():
		t.Fatalf("missing = %v", got.Missing)
	case !got.Exclusive():
		t.Fatalf("unestablished = %v, foreign = %v", got.Unestablished, got.Foreign)
	case got.Identity == nil || got.Identity.ID != selfID:
		t.Fatalf("identity = %+v", got.Identity)
	case len(got.Restrictions) != 5:
		// A repository may be stricter than Burn asks.
		t.Errorf("restrictions = %v", got.Restrictions)
	}
	if err := f.provider().RequireWriterIsolation(context.Background(),
		f.src("apps/api.json"), "burn/run-1"); err != nil {
		t.Errorf("RequireWriterIsolation: %v", err)
	}
}

func TestEachMissingRuleIsARefusal(t *testing.T) {
	for _, missing := range allFour {
		var have []string
		for _, r := range allFour {
			if r != missing {
				have = append(have, r)
			}
		}
		f := isolationFixture(t, have,
			[]map[string]any{burnRuleset([]map[string]any{selfActor("always")}, true)}, me())

		err := f.provider().RequireWriterIsolation(context.Background(),
			f.src("apps/api.json"), "burn/run-1")
		switch {
		case !errors.Is(err, ErrNotIsolated):
			t.Errorf("missing %s = %v", missing, err)
		case !errors.Is(err, execute.ErrNotEligible):
			t.Errorf("missing %s: %v is not a refusal to proceed", missing, err)
		case !strings.Contains(err.Error(), missing):
			t.Errorf("missing %s: %v does not say which rule", missing, err)
		}
	}
}

func TestActiveRestrictionsAloneAreNeverEnough(t *testing.T) {
	for _, tc := range []struct {
		name string
		sets []map[string]any
		who  any
		says string
	}{
		{"the bypass list is withheld",
			[]map[string]any{burnRuleset(nil, false)}, me(),
			"write access to the ruleset"},
		{"a team may bypass",
			[]map[string]any{burnRuleset([]map[string]any{selfActor("always"),
				{"actor_id": 99, "actor_type": "Team", "bypass_mode": "always"}}, true)}, me(),
			"other than Burn may bypass"},
		{"a repository role may bypass — being inside a set is not being the set",
			[]map[string]any{burnRuleset([]map[string]any{
				{"actor_id": 5, "actor_type": "RepositoryRole", "bypass_mode": "always"}}, true)}, me(),
			"other than Burn may bypass"},
		{"an organization admin may bypass",
			[]map[string]any{burnRuleset([]map[string]any{
				{"actor_id": nil, "actor_type": "OrganizationAdmin", "bypass_mode": "always"}}, true)}, me(),
			"other than Burn may bypass"},
		{"an app with the same numeric id but another type",
			[]map[string]any{burnRuleset([]map[string]any{
				{"actor_id": selfID, "actor_type": "Integration", "bypass_mode": "always"}}, true)}, me(),
			"other than Burn may bypass"},
		{"the credential cannot be identified",
			[]map[string]any{burnRuleset([]map[string]any{selfActor("always")}, true)}, nil,
			"own identity"},
		{"the rulesets cannot be listed",
			nil, me(), "could not be listed"},
		{"Burn may bypass only for pull requests, which is not the push it makes",
			[]map[string]any{burnRuleset([]map[string]any{selfActor("pull_request")}, true)}, me(),
			"does not permit the direct push"},
		{"nobody may bypass, so Burn may not write either",
			[]map[string]any{burnRuleset([]map[string]any{}, true)}, me(),
			"no ruleset lists Burn as a bypass actor"},
		{"a second ruleset hides its list",
			[]map[string]any{
				burnRuleset([]map[string]any{selfActor("always")}, true),
				{"id": 8, "name": "org wide", "target": "branch", "source_type": "Organization",
					"source": "org", "enforcement": "active"}}, me(),
			"write access to the ruleset"},
	} {
		f := isolationFixture(t, allFour, tc.sets, tc.who)
		err := f.provider().RequireWriterIsolation(context.Background(),
			f.src("apps/api.json"), "burn/run-1")
		switch {
		case !errors.Is(err, ErrNotIsolated):
			t.Errorf("%s = %v", tc.name, err)
		case !strings.Contains(err.Error(), tc.says):
			t.Errorf("%s: %v", tc.name, err)
		case strings.Contains(err.Error(), "is missing ["):
			t.Errorf("%s: refused for the wrong reason — the restrictions were active: %v", tc.name, err)
		}
	}
}

func TestOnlyActiveBranchRulesetsAreExamined(t *testing.T) {
	f := isolationFixture(t, allFour, []map[string]any{
		burnRuleset([]map[string]any{selfActor("always")}, true),
		// Evaluate-mode and disabled rulesets are not in force; a tag
		// ruleset cannot restrict a branch. None of them withholding a
		// bypass list is a reason to refuse.
		{"id": 9, "name": "dry run", "target": "branch", "enforcement": "evaluate"},
		{"id": 10, "name": "off", "target": "branch", "enforcement": "disabled"},
		{"id": 11, "name": "tags", "target": "tag", "enforcement": "active"},
	}, me())

	if err := f.provider().RequireWriterIsolation(context.Background(),
		f.src("apps/api.json"), "burn/run-1"); err != nil {
		t.Errorf("RequireWriterIsolation: %v", err)
	}
}

func TestRulesThatCannotBeReadRefuseJustAsFirmly(t *testing.T) {
	for _, status := range []int{401, 403, 404, 429, 500, 503} {
		f := newFixture(t)
		f.json("/repos/org/infra/rules/branches/burn/run-1", status,
			map[string]string{"message": "nope"})

		err := f.provider().RequireWriterIsolation(context.Background(),
			f.src("apps/api.json"), "burn/run-1")
		switch {
		case !errors.Is(err, ErrNotIsolated):
			t.Errorf("%d = %v", status, err)
		case !strings.Contains(err.Error(), "could not be examined"):
			t.Errorf("%d: %v", status, err)
		}
	}

	// A malformed body is the same answer: the question was not answered.
	f := newFixture(t)
	f.handle("/repos/org/infra/rules/branches/burn/run-1", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"not":"an array"}`))
	})
	if err := f.provider().RequireWriterIsolation(context.Background(),
		f.src("apps/api.json"), "burn/run-1"); !errors.Is(err, ErrNotIsolated) {
		t.Errorf("a malformed answer = %v", err)
	}
}

func TestTheIsolationCheckOnlyReads(t *testing.T) {
	f := isolationFixture(t, allFour,
		[]map[string]any{burnRuleset([]map[string]any{selfActor("always")}, true)}, me())

	if err := f.provider().RequireWriterIsolation(context.Background(),
		f.src("apps/api.json"), "burn/run-1"); err != nil {
		t.Fatal(err)
	}
	for _, call := range f.seen {
		if !strings.HasPrefix(call, http.MethodGet+" ") {
			t.Errorf("the isolation check made a non-GET request: %s", call)
		}
	}
	if len(f.seen) != 3 {
		t.Errorf("calls = %v", f.seen)
	}
}

func TestAWithheldListIsFollowedUpAndNeverAssumedEmpty(t *testing.T) {
	f := newFixture(t)
	f.json("/repos/org/infra/rules/branches/burn/run-1", 200, rules(allFour...))
	f.json("/user", 200, me())
	f.json("/repos/org/infra/rulesets", 200, []map[string]any{burnRuleset(nil, false)})
	f.json("/repos/org/infra/rulesets/7", 200,
		burnRuleset([]map[string]any{selfActor("always")}, true))

	if err := f.provider().RequireWriterIsolation(context.Background(),
		f.src("apps/api.json"), "burn/run-1"); err != nil {
		t.Errorf("RequireWriterIsolation: %v", err)
	}

	// And when the follow-up is refused, the list stays unknown.
	g := newFixture(t)
	g.json("/repos/org/infra/rules/branches/burn/run-1", 200, rules(allFour...))
	g.json("/user", 200, me())
	g.json("/repos/org/infra/rulesets", 200, []map[string]any{burnRuleset(nil, false)})
	g.json("/repos/org/infra/rulesets/7", 403, map[string]string{"message": "forbidden"})

	err := g.provider().RequireWriterIsolation(context.Background(),
		g.src("apps/api.json"), "burn/run-1")
	if !errors.Is(err, ErrNotIsolated) || !strings.Contains(err.Error(), "write access to the ruleset") {
		t.Errorf("a refused follow-up = %v", err)
	}
}

func TestIsolationNeedsABranch(t *testing.T) {
	f := newFixture(t)
	if _, err := f.provider().CheckWriterIsolation(context.Background(),
		"https://github.com/org/infra", "  "); err == nil ||
		!strings.Contains(err.Error(), "no branch to check") {
		t.Errorf("an empty branch = %v", err)
	}
	if len(f.seen) != 0 {
		t.Errorf("a refused check still sent %v", f.seen)
	}
}

package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// Exclusive isolation is a statement about every actor that can bypass every
// ruleset in force. A truncated enumeration is indistinguishable from a
// repository whose later pages happen to be clean.
//
// Documented contract these tests are written against
// (docs.github.com/en/rest/repos/rules, "Get all repository rulesets", and
// docs.github.com/en/rest/using-the-rest-api/using-pagination-in-the-rest-api,
// both read 2026-12-14):
//
//   - per_page is "The number of results per page (max 100)", default 30;
//   - page is "The page number of the results to fetch", default 1;
//   - includes_parents means "Include rulesets configured at higher levels
//     that apply to this repository" (default true), so inherited rulesets
//     arrive in this same paginated collection;
//   - pagination is complete when "the link header no longer includes a link
//     to the next page", and "If the endpoint does not support pagination, or
//     if all results fit on a single page, the link header will be omitted."

// pagedFixture serves the three endpoints the gate reads, with the ruleset
// listing answered page by page. A page may carry a link header, a status or
// a raw body.
type page struct {
	sets   []map[string]any
	raw    string
	status int
	next   string // the exact link header to send
}

func pagedFixture(t *testing.T, pages ...page) (*fixture, *[]string) {
	t.Helper()
	f := newFixture(t)
	f.json("/repos/org/infra/rules/branches/burn/run-1", 200, rules(allFour...))
	f.json("/user", 200, me())

	asked := []string{}
	f.handle("/repos/org/infra/rulesets", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("page")
		asked = append(asked, q)
		n := 1
		fmt.Sscanf(q, "%d", &n)
		if n < 1 || n > len(pages) {
			// Past the end: an empty page with no link header.
			w.Write([]byte("[]"))
			return
		}
		p := pages[n-1]
		if p.next != "" {
			w.Header().Set("Link", p.next)
		}
		if p.status != 0 {
			w.WriteHeader(p.status)
			return
		}
		if p.raw != "" {
			w.Write([]byte(p.raw))
			return
		}
		if p.sets == nil {
			p.sets = []map[string]any{}
		}
		json.NewEncoder(w).Encode(p.sets)
	})
	return f, &asked
}

// nextLink is the shape GitHub sends. TestTheLinkHeaderIsNeverFollowed
// deliberately uses a different host.
func nextLink(n int) string {
	return fmt.Sprintf(`<https://api.github.com/repos/org/infra/rulesets?page=%d>; rel="next", `+
		`<https://api.github.com/repos/org/infra/rulesets?page=9>; rel="last"`, n)
}

func gate(f *fixture) error {
	return f.provider().RequireWriterIsolation(context.Background(),
		f.src("apps/api.json"), "burn/run-1")
}

// One page and no link header: the documented shape of a complete collection
// that fits on a single page.
func TestACompleteSinglePageCollectionIsExamined(t *testing.T) {
	f, asked := pagedFixture(t, page{
		sets: []map[string]any{burnRuleset([]map[string]any{selfActor("always")}, true)}})

	if err := gate(f); err != nil {
		t.Fatalf("a complete single page = %v", err)
	}
	if len(*asked) != 1 || (*asked)[0] != "1" {
		t.Errorf("pages asked for = %v", *asked)
	}
}

func TestACompleteMultiPageCollectionIsExamined(t *testing.T) {
	f, asked := pagedFixture(t,
		page{sets: []map[string]any{burnRuleset([]map[string]any{selfActor("always")}, true)},
			next: nextLink(2)},
		page{sets: []map[string]any{{"id": 8, "name": "org wide", "target": "branch",
			"source_type": "Organization", "source": "org", "enforcement": "active",
			"bypass_actors": []map[string]any{selfActor("always")}}},
			next: nextLink(3)},
		page{sets: []map[string]any{{"id": 9, "name": "tags", "target": "tag",
			"enforcement": "active"}}})

	if err := gate(f); err != nil {
		t.Fatalf("a complete multi-page collection = %v", err)
	}
	if got := strings.Join(*asked, ","); got != "1,2,3" {
		t.Errorf("pages asked for = %q", got)
	}
}

func TestAForeignBypassActorOnASubsequentPageRefuses(t *testing.T) {
	f, asked := pagedFixture(t,
		page{sets: []map[string]any{burnRuleset([]map[string]any{selfActor("always")}, true)},
			next: nextLink(2)},
		page{sets: []map[string]any{{"id": 8, "name": "org wide", "target": "branch",
			"source_type": "Organization", "source": "org", "enforcement": "active",
			"bypass_actors": []map[string]any{
				{"actor_id": 99, "actor_type": "Team", "bypass_mode": "always"}}}}})

	err := gate(f)
	switch {
	case !errors.Is(err, ErrNotIsolated):
		t.Fatalf("a foreign actor on page 2 = %v", err)
	case !strings.Contains(err.Error(), "other than Burn may bypass"):
		t.Fatalf("%v", err)
	case !strings.Contains(err.Error(), "Team"):
		t.Errorf("the refusal does not name the actor: %v", err)
	}
	if len(*asked) != 2 {
		t.Errorf("pages asked for = %v", *asked)
	}
}

func TestAnUnreadableSubsequentPageRefuses(t *testing.T) {
	for _, status := range []int{401, 403, 404, 429, 500, 503} {
		f, _ := pagedFixture(t,
			page{sets: []map[string]any{burnRuleset([]map[string]any{selfActor("always")}, true)},
				next: nextLink(2)},
			page{status: status})

		err := gate(f)
		switch {
		case !errors.Is(err, ErrNotIsolated):
			t.Errorf("page 2 answering %d = %v", status, err)
		case !strings.Contains(err.Error(), "page 2 of the ruleset listing"):
			t.Errorf("page 2 answering %d: %v", status, err)
		}
	}
}

func TestAMalformedSubsequentPageRefuses(t *testing.T) {
	for _, body := range []string{`{"not":"an array"}`, `<html>502</html>`, `[{"id":`} {
		f, _ := pagedFixture(t,
			page{sets: []map[string]any{burnRuleset([]map[string]any{selfActor("always")}, true)},
				next: nextLink(2)},
			page{raw: body})

		if err := gate(f); !errors.Is(err, ErrNotIsolated) ||
			!strings.Contains(err.Error(), "page 2 of the ruleset listing") {
			t.Errorf("a malformed page 2 (%q) = %v", body, err)
		}
	}
}

func TestAnEndlessListingIsBoundedAndRefused(t *testing.T) {
	f := newFixture(t)
	f.json("/repos/org/infra/rules/branches/burn/run-1", 200, rules(allFour...))
	f.json("/user", 200, me())
	asked := 0
	f.handle("/repos/org/infra/rulesets", func(w http.ResponseWriter, r *http.Request) {
		asked++
		// Every page offers another, and every id is new, so nothing but the
		// bound can stop this.
		w.Header().Set("Link", nextLink(asked+1))
		json.NewEncoder(w).Encode([]map[string]any{{"id": 1000 + asked, "target": "branch",
			"enforcement":   "active",
			"bypass_actors": []map[string]any{selfActor("always")}}})
	})

	err := gate(f)
	switch {
	case !errors.Is(err, ErrNotIsolated):
		t.Fatalf("an endless listing = %v", err)
	case !strings.Contains(err.Error(), "could not be enumerated completely"):
		t.Fatalf("%v", err)
	}
	if asked != maxRulesetPages {
		t.Errorf("the listing was asked for %d pages, and the bound is %d", asked, maxRulesetPages)
	}
}

func TestADuplicateRulesetIdentityAcrossPagesRefuses(t *testing.T) {
	clean := burnRuleset([]map[string]any{selfActor("always")}, true)
	f, _ := pagedFixture(t,
		page{sets: []map[string]any{clean}, next: nextLink(2)},
		page{sets: []map[string]any{clean}})

	err := gate(f)
	if !errors.Is(err, ErrNotIsolated) ||
		!strings.Contains(err.Error(), "does not describe a single collection") {
		t.Fatalf("a repeated ruleset id = %v", err)
	}
}

func TestARulesetWithNoIdentityRefuses(t *testing.T) {
	f, _ := pagedFixture(t, page{sets: []map[string]any{
		{"name": "nameless", "target": "branch", "enforcement": "active"}}})

	if err := gate(f); !errors.Is(err, ErrNotIsolated) ||
		!strings.Contains(err.Error(), "a ruleset with no id") {
		t.Errorf("a ruleset with no id = %v", err)
	}
}

func TestAContradictoryFollowUpRefuses(t *testing.T) {
	f, _ := pagedFixture(t, page{sets: []map[string]any{burnRuleset(nil, false)}})
	// Asked about 7, answers about 8 — with a bypass list that would have
	// satisfied the gate.
	other := burnRuleset([]map[string]any{selfActor("always")}, true)
	other["id"] = 8
	f.json("/repos/org/infra/rulesets/7", 200, other)

	err := gate(f)
	if !errors.Is(err, ErrNotIsolated) ||
		!strings.Contains(err.Error(), "the response names ruleset 8") {
		t.Fatalf("a contradictory follow-up = %v", err)
	}
}

func TestTheLinkHeaderIsNeverFollowed(t *testing.T) {
	f := newFixture(t)
	f.json("/repos/org/infra/rules/branches/burn/run-1", 200, rules(allFour...))
	f.json("/user", 200, me())
	asked := []string{}
	f.handle("/repos/org/infra/rulesets", func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.RequestURI())
		if len(asked) == 1 {
			w.Header().Set("Link",
				`<https://attacker.invalid/steal?t=1>; rel="next", `+
					`<http://api.github.com/plain>; rel="last"`)
		}
		json.NewEncoder(w).Encode([]map[string]any{{"id": 100 + len(asked), "target": "branch",
			"enforcement": "active", "bypass_actors": []map[string]any{selfActor("always")}}})
	})

	if err := gate(f); err != nil {
		t.Fatalf("gate = %v", err)
	}
	// The second request went where Burn decided, not where the header said.
	if len(asked) != 2 {
		t.Fatalf("requests = %v", asked)
	}
	for _, uri := range asked {
		if !strings.HasPrefix(uri, "/repos/org/infra/rulesets?includes_parents=true&per_page=100&page=") {
			t.Errorf("a request was built from the link header: %q", uri)
		}
	}
	if !strings.Contains(asked[1], "page=2") {
		t.Errorf("the second request = %q", asked[1])
	}
	// And nothing was addressed off-fixture, independently of the guard.
	if len(f.tr.escaped) != 0 {
		t.Fatalf("something was addressed off-fixture: %v", f.tr.escaped)
	}
}

// The documented maximum per_page is sent, so the fewest pages are needed and
// the bound is as far from reach as it can be.
func TestTheDocumentedMaximumPageSizeIsRequested(t *testing.T) {
	f, _ := pagedFixture(t, page{
		sets: []map[string]any{burnRuleset([]map[string]any{selfActor("always")}, true)}})
	if err := gate(f); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, call := range f.seen {
		if strings.Contains(call, "/rulesets") {
			found = true
		}
	}
	if !found {
		t.Fatal("the listing was never requested")
	}
	if perPage != 100 {
		t.Errorf("per_page = %d, and the documented maximum is 100", perPage)
	}
}

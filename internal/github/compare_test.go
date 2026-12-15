package github

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/tanrikuluozlem/burn/internal/execute"
)

// The fixtures answer the documented shape: status, ahead_by, behind_by,
// base_commit, commits each with a parents array, and a files array. Both
// documented caps — 250 commits, 300 files — are silent, so each is exercised
// by an answer that sits at the cap and says nothing.

func comparison(status string, ahead int, commits []map[string]any, files []map[string]any) map[string]any {
	return map[string]any{
		"status": status, "ahead_by": ahead, "behind_by": 0,
		"total_commits": len(commits),
		"base_commit":   map[string]string{"sha": baseCommit},
		"commits":       commits, "files": files,
	}
}

func commitOn(sha, parent string) map[string]any {
	return map[string]any{"sha": sha, "parents": []map[string]string{{"sha": parent}}}
}

func changedFile(path, status string) map[string]any {
	return map[string]any{"filename": path, "status": status}
}

func TestCompareReadsTheDocumentedShape(t *testing.T) {
	f := newFixture(t)
	f.json("/repos/org/infra/compare/"+baseCommit+"..."+headCommit, 200,
		comparison("ahead", 1, []map[string]any{commitOn(headCommit, baseCommit)},
			[]map[string]any{changedFile("apps/api.json", "modified")}))

	d, err := f.provider().Compare(context.Background(), f.src("apps/api.json"), baseCommit, headCommit)
	if err != nil {
		t.Fatalf("Compare: %v", err)
	}
	switch {
	case d.Status != "ahead" || d.AheadBy != 1 || d.BehindBy != 0:
		t.Fatalf("diff = %+v", d)
	case !d.Complete:
		t.Fatal("a comparison below both caps was reported incomplete")
	case len(d.Commits) != 1 || d.Commits[0].SHA != headCommit:
		t.Fatalf("commits = %+v", d.Commits)
	case len(d.Commits[0].Parents) != 1 || d.Commits[0].Parents[0] != baseCommit:
		t.Fatalf("parents = %v", d.Commits[0].Parents)
	case len(d.Paths) != 1 || d.Paths[0] != "apps/api.json":
		t.Fatalf("paths = %v", d.Paths)
	}
}

func TestCompareCountsBothSidesOfARename(t *testing.T) {
	f := newFixture(t)
	renamed := changedFile("apps/api-renamed.json", "renamed")
	renamed["previous_filename"] = "apps/api.json"
	f.json("/repos/org/infra/compare/"+baseCommit+"..."+headCommit, 200,
		comparison("ahead", 1, []map[string]any{commitOn(headCommit, baseCommit)},
			[]map[string]any{renamed}))

	d, err := f.provider().Compare(context.Background(), f.src("x"), baseCommit, headCommit)
	if err != nil {
		t.Fatalf("Compare: %v", err)
	}
	if len(d.Paths) != 2 {
		t.Fatalf("paths = %v", d.Paths)
	}

	// A rename that does not say where it came from leaves a path unknown.
	g := newFixture(t)
	bare := changedFile("apps/api-renamed.json", "renamed")
	g.json("/repos/org/infra/compare/"+baseCommit+"..."+headCommit, 200,
		comparison("ahead", 1, []map[string]any{commitOn(headCommit, baseCommit)},
			[]map[string]any{bare}))
	if _, err := g.provider().Compare(context.Background(), g.src("x"), baseCommit, headCommit); err == nil ||
		!strings.Contains(err.Error(), "no previous name") {
		t.Errorf("a nameless rename = %v", err)
	}
}

// At either documented cap nothing is established. GitHub signals it with a
// shorter answer and nothing else, so the cap is the only signal there is.
func TestAComparisonAtADocumentedCapIsNotComplete(t *testing.T) {
	var files []map[string]any
	for i := 0; i < compareFileCap; i++ {
		files = append(files, changedFile(fmt.Sprintf("apps/f%d.json", i), "modified"))
	}
	f := newFixture(t)
	f.json("/repos/org/infra/compare/"+baseCommit+"..."+headCommit, 200,
		comparison("ahead", 1, []map[string]any{commitOn(headCommit, baseCommit)}, files))
	d, err := f.provider().Compare(context.Background(), f.src("x"), baseCommit, headCommit)
	if err != nil {
		t.Fatalf("Compare: %v", err)
	}
	if d.Complete {
		t.Error("a comparison at the 300-file cap was reported complete")
	}

	var commits []map[string]any
	for i := 0; i < compareCommitCap; i++ {
		commits = append(commits, commitOn(oid(byte(i)), baseCommit))
	}
	g := newFixture(t)
	g.json("/repos/org/infra/compare/"+baseCommit+"..."+headCommit, 200,
		comparison("ahead", compareCommitCap, commits, nil))
	d, err = g.provider().Compare(context.Background(), g.src("x"), baseCommit, headCommit)
	if err != nil {
		t.Fatalf("Compare: %v", err)
	}
	if d.Complete {
		t.Error("a comparison at the 250-commit cap was reported complete")
	}
}

func TestCompareRefusesAnAnswerItCannotRead(t *testing.T) {
	for _, tc := range []struct {
		name string
		body any
		says string
	}{
		{"no status", comparison("", 0, nil, nil), "returned no status"},
		{"an undocumented status", comparison("sideways", 0, nil, nil), "not one of the documented"},
		{"another base", map[string]any{"status": "ahead", "ahead_by": 0,
			"base_commit": map[string]string{"sha": otherCommit}}, "the response is against"},
		{"a commit that is not an oid", comparison("ahead", 1,
			[]map[string]any{commitOn("HEAD", baseCommit)}, nil), "not a git object id"},
		{"a parent that is not an oid", comparison("ahead", 1,
			[]map[string]any{commitOn(headCommit, "main")}, nil), "not a git object id"},
		{"a commit with no parent", comparison("ahead", 1,
			[]map[string]any{{"sha": headCommit}}, nil), "names no parent"},
		{"a file with no name", comparison("ahead", 1,
			[]map[string]any{commitOn(headCommit, baseCommit)},
			[]map[string]any{changedFile("", "modified")}), "changed file with no name"},
		{"a file with an undocumented status", comparison("ahead", 1,
			[]map[string]any{commitOn(headCommit, baseCommit)},
			[]map[string]any{changedFile("apps/api.json", "vanished")}), "not one of the documented"},
		{"ahead_by disagrees with the commits", comparison("ahead", 4,
			[]map[string]any{commitOn(headCommit, baseCommit)}, nil), "reports 4 commits ahead and lists 1"},
	} {
		f := newFixture(t)
		f.json("/repos/org/infra/compare/"+baseCommit+"..."+headCommit, 200, tc.body)
		_, err := f.provider().Compare(context.Background(), f.src("x"), baseCommit, headCommit)
		if !errors.Is(err, execute.ErrAmbiguousOutcome) || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s = %v", tc.name, err)
		}
	}
}

func TestCompareNeedsTwoImmutableCommits(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct{ base, head string }{
		{"main", headCommit},
		{baseCommit, "burn/run-1"},
		{"", headCommit},
		{baseCommit, baseCommit[:7]},
	} {
		_, err := f.provider().Compare(context.Background(), f.src("x"), tc.base, tc.head)
		if !errors.Is(err, execute.ErrRemoteConflict) ||
			!strings.Contains(err.Error(), "not a git object id") {
			t.Errorf("compare %q...%q = %v", tc.base, tc.head, err)
		}
	}
	if len(f.seen) != 0 {
		t.Errorf("a refused comparison still sent %v", f.seen)
	}
}

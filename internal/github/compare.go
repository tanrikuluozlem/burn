package github

import (
	"context"
	"net/http"

	"github.com/tanrikuluozlem/burn/internal/execute"
	"github.com/tanrikuluozlem/burn/internal/gitops"
)

// Comparing two commits.
//
// Verified against docs.github.com/en/rest/commits/commits, "Compare two
// commits" (REST API version 2022-11-28, read 2026-12-14):
//
//   - the path is {base}...{head} — three dots — for two refs in the same
//     repository;
//   - "When calling this endpoint without any paging parameter (per_page or
//     page), the returned list is limited to 250 commits";
//   - "The list of changed files is only shown on the first page of results,
//     and it includes up to 300 changed files for the entire comparison";
//   - status is an enum of diverged, ahead, behind, identical;
//   - ahead_by and behind_by are integers; base_commit and merge_base_commit
//     are commit objects; each commit carries a required parents array of
//     objects with sha.
//
// Both caps are silent: GitHub signals neither with an error nor a flag, so a
// comparison at either cap is reported as not complete and the caller refuses
// rather than reading a short list as a small change. No paging parameter is
// sent, because the documented consequence is that the file list disappears
// from later pages.

// compareCommitCap and compareFileCap are the documented limits above.
const (
	compareCommitCap = 250
	compareFileCap   = 300
)

type compareCommit struct {
	SHA     string `json:"sha"`
	Parents []struct {
		SHA string `json:"sha"`
	} `json:"parents"`
}

type compareResponse struct {
	Status       string `json:"status"`
	AheadBy      int    `json:"ahead_by"`
	BehindBy     int    `json:"behind_by"`
	TotalCommits int    `json:"total_commits"`
	BaseCommit   struct {
		SHA string `json:"sha"`
	} `json:"base_commit"`
	MergeBaseCommit struct {
		SHA string `json:"sha"`
	} `json:"merge_base_commit"`
	Commits []compareCommit `json:"commits"`
	Files   []fileEntry     `json:"files"`
}

// Compare returns what differs between two commits.
//
// Both arguments must be immutable object ids. A branch name would make the
// answer describe whatever the branch pointed at when the server read it,
// which is the opposite of what this is for.
func (p *Provider) Compare(ctx context.Context, src gitops.Source, base, head string) (*execute.Diff, error) {
	r, err := p.parseRepo(src.RepoURL)
	if err != nil {
		return nil, err
	}
	if err := objectID(base, "base commit"); err != nil {
		return nil, p.errorf("%w: %v", execute.ErrRemoteConflict, err)
	}
	if err := objectID(head, "head commit"); err != nil {
		return nil, p.errorf("%w: %v", execute.ErrRemoteConflict, err)
	}

	var out compareResponse
	status, err := p.call(ctx, http.MethodGet,
		r.path()+"/compare/"+escape(base)+"..."+escape(head), nil, &out)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, p.errorf("%w: comparing %s and %s answered %d, not 200",
			execute.ErrAmbiguousOutcome, base, head, status)
	}

	switch out.Status {
	case "ahead", "behind", "identical", "diverged":
	case "":
		return nil, p.errorf("%w: the comparison of %s and %s returned no status",
			execute.ErrAmbiguousOutcome, base, head)
	default:
		return nil, p.errorf("%w: the comparison of %s and %s returned status %q, which is not one "+
			"of the documented values", execute.ErrAmbiguousOutcome, base, head, sanitize(out.Status))
	}
	// base_commit is the host's echo of the left-hand side; a response describing
	// some other pair answers a different question.
	if out.BaseCommit.SHA != base {
		return nil, p.errorf("%w: %s and %s were compared and the response is against %q",
			execute.ErrAmbiguousOutcome, base, head, sanitize(out.BaseCommit.SHA))
	}

	diff := &execute.Diff{
		Status:   out.Status,
		AheadBy:  out.AheadBy,
		BehindBy: out.BehindBy,
		Complete: true,
	}
	for _, c := range out.Commits {
		if err := objectID(c.SHA, "compared commit"); err != nil {
			return nil, p.errorf("%w: comparing %s and %s: %v",
				execute.ErrAmbiguousOutcome, base, head, err)
		}
		entry := execute.DiffCommit{SHA: c.SHA}
		for _, parent := range c.Parents {
			// A commit with an unreadable parent cannot be shown to build on the
			// authorized base.
			if err := objectID(parent.SHA, "parent commit"); err != nil {
				return nil, p.errorf("%w: commit %s in the comparison of %s and %s: %v",
					execute.ErrAmbiguousOutcome, c.SHA, base, head, err)
			}
			entry.Parents = append(entry.Parents, parent.SHA)
		}
		if len(entry.Parents) == 0 {
			return nil, p.errorf("%w: commit %s in the comparison of %s and %s names no parent, so "+
				"what it builds on is unknown", execute.ErrAmbiguousOutcome, c.SHA, base, head)
		}
		diff.Commits = append(diff.Commits, entry)
	}

	seen := map[string]bool{}
	add := func(path string) {
		if path == "" || seen[path] {
			return
		}
		seen[path] = true
		diff.Paths = append(diff.Paths, path)
	}
	for _, f := range out.Files {
		if f.Filename == "" {
			return nil, p.errorf("%w: the comparison of %s and %s lists a changed file with no "+
				"name; a path that cannot be read cannot be excluded from the authorized scope "+
				"either", execute.ErrAmbiguousOutcome, base, head)
		}
		if !knownFileStatus(f.Status) {
			return nil, p.errorf("%w: the comparison of %s and %s lists %q with status %q, which is "+
				"not one of the documented values", execute.ErrAmbiguousOutcome, base, head,
				sanitize(f.Filename), sanitize(f.Status))
		}
		add(f.Filename)
		// A rename touches two paths. Counting only the new name would make
		// a rename of some other file look like it changed nothing.
		if f.Status == "renamed" || f.Status == "copied" {
			if f.PreviousFilename == "" {
				return nil, p.errorf("%w: the comparison of %s and %s lists %q as %q with no "+
					"previous name, so the other path it touches is unknown",
					execute.ErrAmbiguousOutcome, base, head, sanitize(f.Filename), sanitize(f.Status))
			}
			add(f.PreviousFilename)
		}
	}

	// At either documented cap nothing is established: the list is reported
	// as not complete, and the caller refuses.
	if len(out.Files) >= compareFileCap || len(out.Commits) >= compareCommitCap {
		diff.Complete = false
	}
	// A commit count that disagrees with the comparison's own ahead_by means one
	// of the two is wrong and there is no way to tell which.
	if diff.Complete && out.AheadBy != len(out.Commits) {
		return nil, p.errorf("%w: the comparison of %s and %s reports %d commits ahead and lists "+
			"%d, so what the branch contains cannot be established",
			execute.ErrAmbiguousOutcome, base, head, out.AheadBy, len(out.Commits))
	}
	if diff.Complete && out.TotalCommits != 0 && out.TotalCommits != len(out.Commits) {
		return nil, p.errorf("%w: the comparison of %s and %s reports %d commits in total and lists "+
			"%d", execute.ErrAmbiguousOutcome, base, head, out.TotalCommits, len(out.Commits))
	}
	return diff, nil
}

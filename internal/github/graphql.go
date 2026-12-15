package github

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"

	"github.com/tanrikuluozlem/burn/internal/execute"
)

// The conditional write.
//
// REST's contents endpoint conditions a write on the blob being replaced, so
// it permits a commit on top of somebody else's change to a different file.
// createCommitOnBranch conditions it on the branch head instead.
//
// Verified against the public GitHub GraphQL schema
// (docs.github.com/public/fpt/schema.docs.graphql, retrieved 2026-12-14):
//
//	input CreateCommitOnBranchInput {
//	  branch: CommittableBranch!
//	  clientMutationId: String
//	  expectedHeadOid: GitObjectID!   # "The git commit oid expected at the
//	                                  #  head of the branch prior to the commit"
//	  fileChanges: FileChanges
//	  message: CommitMessage!
//	}
//	input CommittableBranch { branchName: String, id: ID, repositoryNameWithOwner: String }
//	input FileChanges { additions: [FileAddition!] = [], deletions: [FileDeletion!] = [] }
//	input FileAddition { contents: Base64String!, path: String! }
//	input CommitMessage { body: String, headline: String! }
//	type CreateCommitOnBranchPayload { clientMutationId: String, commit: Commit, ref: Ref }
//
// expectedHeadOid is non-null, so the mutation cannot be made unconditional.
// The schema also documents that the commit is authored by the credential's
// owner, so Burn sets no author.
const createCommitOnBranch = `mutation($input: CreateCommitOnBranchInput!) {
  createCommitOnBranch(input: $input) {
    commit { oid }
    ref { name target { oid } }
  }
}`

// graphqlRequest is the documented transport shape: a query and its variables.
type graphqlRequest struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables"`
}

// graphqlError is one entry of the documented errors array. Only the
// structured fields are read: the message is not used for classification and
// never reaches a Burn error.
type graphqlError struct {
	Type string   `json:"type"`
	Path []any    `json:"path"`
	Ext  struct{} `json:"extensions"`
}

type commitResponse struct {
	Data *struct {
		CreateCommitOnBranch *struct {
			Commit *struct {
				OID string `json:"oid"`
			} `json:"commit"`
			Ref *struct {
				Name   string `json:"name"`
				Target *struct {
					OID string `json:"oid"`
				} `json:"target"`
			} `json:"ref"`
		} `json:"createCommitOnBranch"`
	} `json:"data"`
	Errors []graphqlError `json:"errors"`
}

// commitOnBranch performs the conditional write.
//
// GraphQL answers almost everything with HTTP 200 and an errors array, and
// GitHub documents no machine-readable code for "the head was not what you
// expected". Reading the server's prose would make Burn's safety depend on an
// error string, so anything that is not a fully validated success is an
// ambiguous outcome: nothing retries and nothing reports it as clean.
//
// There is no fallback to the REST contents write.
func (p *Provider) commitOnBranch(ctx context.Context, r repo, branch, expectedHead,
	path string, content []byte, headline string) (string, error) {

	if err := objectID(expectedHead, "expected head commit"); err != nil {
		return "", p.errorf("%w: %v", execute.ErrRemoteConflict, err)
	}

	input := map[string]any{
		"branch": map[string]any{
			"repositoryNameWithOwner": r.owner + "/" + r.name,
			"branchName":              branch,
		},
		"expectedHeadOid": expectedHead,
		"message":         map[string]any{"headline": headline},
		"fileChanges": map[string]any{
			"additions": []map[string]any{{
				"path":     path,
				"contents": base64.StdEncoding.EncodeToString(content),
			}},
		},
	}

	var out commitResponse
	status, err := p.call(ctx, http.MethodPost, "/graphql",
		graphqlRequest{Query: createCommitOnBranch, Variables: map[string]any{"input": input}}, &out)
	if err != nil {
		// The classification boundary. call returns errors through Burn's REST
		// classifier, which is right for REST and wrong here: a 401, 403, 404, 409 or
		// 422 says nothing about whether an already-dispatched mutation was applied.
		// Only failures before the request leaves the process stay definitive, and
		// they carry errNotSent.
		if errors.Is(err, errNotSent) {
			return "", err
		}
		return "", p.errorf("%w: the conditional write to %s was dispatched and %s, so whether the "+
			"commit was made is not established; nothing about this is retried and nothing falls "+
			"back to an unconditional write", execute.ErrAmbiguousOutcome, sanitize(branch),
			dispatchedOutcome(status))
	}
	if status != http.StatusOK {
		return "", p.errorf("%w: the conditional write to %s answered %d, not 200",
			execute.ErrAmbiguousOutcome, branch, status)
	}

	// Errors count even alongside data: GraphQL permits a partial response,
	// and Burn cannot act on one.
	if len(out.Errors) > 0 {
		return "", p.errorf("%w: the conditional write to %s returned %d error(s) of type %s; "+
			"whether the branch moved is not something the response says in a form Burn will "+
			"interpret, so the outcome is unknown", execute.ErrAmbiguousOutcome, branch,
			len(out.Errors), errorTypes(out.Errors))
	}

	switch {
	case out.Data == nil || out.Data.CreateCommitOnBranch == nil:
		return "", p.errorf("%w: the conditional write to %s returned no payload",
			execute.ErrAmbiguousOutcome, branch)
	case out.Data.CreateCommitOnBranch.Commit == nil:
		return "", p.errorf("%w: the conditional write to %s named no commit",
			execute.ErrAmbiguousOutcome, branch)
	}
	payload := out.Data.CreateCommitOnBranch
	commit := payload.Commit.OID
	if err := objectID(commit, "commit"); err != nil {
		return "", p.errorf("%w: the conditional write to %s was accepted and %v",
			execute.ErrAmbiguousOutcome, branch, err)
	}
	// The updated ref must be the branch asked for and must point at the commit
	// just made. Either disagreement means the write landed somewhere Burn did
	// not authorize.
	switch {
	case payload.Ref == nil || payload.Ref.Target == nil:
		return "", p.errorf("%w: the conditional write to %s named no updated reference",
			execute.ErrAmbiguousOutcome, branch)
	case payload.Ref.Name != branch:
		return "", p.errorf("%w: the conditional write was asked for %q and updated %q",
			execute.ErrAmbiguousOutcome, branch, sanitize(payload.Ref.Name))
	case payload.Ref.Target.OID != commit:
		return "", p.errorf("%w: the conditional write to %s made commit %s and left the branch at %s",
			execute.ErrAmbiguousOutcome, branch, commit, sanitize(payload.Ref.Target.OID))
	}
	return commit, nil
}

// dispatchedOutcome describes what came back without implying a
// classification: once the mutation has been sent the sentinel is ambiguous.
func dispatchedOutcome(status int) string {
	if status == 0 {
		return "no answer arrived"
	}
	return describeStatus(status)
}

// errorTypes lists the structured error types, a bounded server-controlled
// vocabulary. The message field is deliberately not read.
func errorTypes(errs []graphqlError) string {
	seen := map[string]bool{}
	var out []string
	for _, e := range errs {
		t := sanitize(e.Type)
		if t == "" {
			t = "(untyped)"
		}
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return strings.Join(out, ", ")
}

package github

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/tanrikuluozlem/burn/internal/execute"
	"github.com/tanrikuluozlem/burn/internal/gitops"
)

// Writer isolation.
//
// Active restrictions are not exclusive isolation: a branch can carry all four
// and still be writable by every actor on the ruleset's bypass list. The gate
// requires the restrictions to be active, every active branch ruleset's bypass
// list to be visible, and every actor on those lists to be Burn's own verified
// identity with a bypass mode that permits a direct push. Any one unavailable
// is a refusal.
//
// A verification is a reading at a moment: an administrator can change a
// ruleset afterwards and no endpoint reports it.

// Verified against docs.github.com (read 2026-12-14):
//
//	GET /repos/{owner}/{repo}/rules/branches/{branch}
//	  "Returns all active rules that apply to the specified branch. The branch
//	   does not need to exist." Each entry carries type and optional parameters
//	  and does not name the ruleset it came from, which is why rulesets are
//	  reasoned about separately.
//
//	GET /repos/{owner}/{repo}/rulesets?includes_parents=true
//	  Lists repository, organization and enterprise rulesets, each with id,
//	  name, target, source_type, source, enforcement, conditions, rules,
//	  bypass_actors and current_user_can_bypass.
//
//	GET /repos/{owner}/{repo}/rulesets/{ruleset_id}
//	  "To prevent leaking sensitive information, the bypass_actors property is
//	   only returned if the user making the API request has write access to
//	   the ruleset."
//
//	GET /user returns the authenticated account with id, login and type.
//
// Rulesets targeting the same branch are aggregated, so one bypass list is
// never the whole answer. How conditions.ref_name patterns match a branch is
// not reimplemented here: the gate requires the bypass list of every active
// branch ruleset instead, which is stronger and answerable from documented
// fields.

// requiredRules together mean the branch is not open to ordinary pushes.
// Burn needs all four: any three leave a way to change what a proposed pull
// request contains.
var requiredRules = []string{"creation", "update", "deletion", "non_fast_forward"}

type branchRule struct {
	Type string `json:"type"`
}

type BypassActor struct {
	// ActorID is a pointer because the documented type is "integer or null",
	// and a null id matches nothing.
	ActorID    *int64 `json:"actor_id"`
	ActorType  string `json:"actor_type"`
	BypassMode string `json:"bypass_mode"`
}

func (a BypassActor) String() string {
	id := "null"
	if a.ActorID != nil {
		id = strconv.FormatInt(*a.ActorID, 10)
	}
	return fmt.Sprintf("%s#%s(%s)", sanitize(a.ActorType), id, sanitize(a.BypassMode))
}

type Ruleset struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Target      string `json:"target"`
	SourceType  string `json:"source_type"`
	Source      string `json:"source"`
	Enforcement string `json:"enforcement"`
	// Bypass is a pointer so an empty list and a withheld one stay
	// distinguishable: GitHub omits the property rather than returning an
	// empty array, and reading absent as empty turns "unknown" into "nobody".
	Bypass               *[]BypassActor `json:"bypass_actors"`
	CurrentUserCanBypass string         `json:"current_user_can_bypass"`
}

func (r Ruleset) Applies() bool { return r.Enforcement == "active" && r.Target == "branch" }

type Identity struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Type  string `json:"type"`
}

// Isolation is the evidence gathered about one branch. Restricted and
// Exclusive answer deliberately different questions.
type Isolation struct {
	Branch string
	// Restrictions are the active rule types reported; Missing are the required
	// ones absent from them.
	Restrictions []string
	Missing      []string
	Rulesets     []Ruleset
	Identity     *Identity
	// Unestablished names each fact that could not be obtained. A non-empty list
	// is a refusal, never a warning.
	Unestablished []string
	Foreign       []string
}

// Restricted reports the weaker fact: the four restrictions are active.
func (i Isolation) Restricted() bool { return len(i.Missing) == 0 }

// Exclusive reports the fact dispatch needs: restricted, and every actor that
// can bypass is Burn.
func (i Isolation) Exclusive() bool {
	return i.Restricted() && len(i.Unestablished) == 0 && len(i.Foreign) == 0
}

// CheckWriterIsolation gathers the evidence. It is read-only.
func (p *Provider) CheckWriterIsolation(ctx context.Context, repoURL, branch string) (*Isolation, error) {
	r, err := p.parseRepo(repoURL)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(branch) == "" {
		return nil, p.errorf("%w: no branch to check", execute.ErrRemoteConflict)
	}
	out := &Isolation{Branch: branch}

	var rules []branchRule
	status, err := p.call(ctx, http.MethodGet,
		r.path()+"/rules/branches/"+escapePath(branch), nil, &rules)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, p.errorf("%w: reading the rules for %q answered %d, not 200",
			execute.ErrAmbiguousOutcome, sanitize(branch), status)
	}
	have := map[string]bool{}
	for _, rule := range rules {
		if rule.Type == "" {
			continue
		}
		have[rule.Type] = true
		out.Restrictions = append(out.Restrictions, sanitize(rule.Type))
	}
	for _, want := range requiredRules {
		if !have[want] {
			out.Missing = append(out.Missing, want)
		}
	}

	// Without the credential's own identity, no bypass actor can be shown to be
	// Burn.
	who, err := p.identity(ctx)
	switch {
	case err != nil:
		out.Unestablished = append(out.Unestablished,
			"the execution credential's own identity ("+err.Error()+")")
	default:
		out.Identity = who
	}

	sets, err := p.rulesets(ctx, r)
	if err != nil {
		out.Unestablished = append(out.Unestablished,
			"the repository's rulesets could not be listed ("+err.Error()+")")
		return out, nil
	}
	out.Rulesets = sets

	mine := 0
	for _, set := range sets {
		if !set.Applies() {
			continue
		}
		where := fmt.Sprintf("ruleset %d (%s, %s)", set.ID, sanitize(set.Name), sanitize(set.SourceType))
		if set.Bypass == nil {
			// Documented: withheld when the credential lacks write access to the
			// ruleset. Burn does not ask for that access, so this is the ordinary
			// outcome and it is a refusal.
			out.Unestablished = append(out.Unestablished, "who may bypass "+where+
				"; the bypass list is returned only to a credential with write access to the ruleset")
			continue
		}
		for _, actor := range *set.Bypass {
			switch {
			case out.Identity == nil:
				out.Unestablished = append(out.Unestablished,
					"whether "+actor.String()+" on "+where+" is Burn")
			case !p.isSelf(actor, out.Identity):
				out.Foreign = append(out.Foreign, actor.String()+" on "+where)
			case actor.BypassMode != "always":
				// Burn pushes directly to the operation branch before any pull request
				// exists, which a pull-request-only or exempt bypass does not permit.
				out.Unestablished = append(out.Unestablished,
					"Burn's bypass of "+where+" is "+sanitize(actor.BypassMode)+
						", which does not permit the direct push Burn makes")
			default:
				mine++
			}
		}
	}
	// A restricted branch with nobody on any bypass list excludes Burn too: a
	// configuration error rather than a danger.
	if out.Restricted() && mine == 0 && len(out.Unestablished) == 0 && len(out.Foreign) == 0 {
		out.Unestablished = append(out.Unestablished,
			"that Burn may write to the operation branch at all; no ruleset lists Burn as a "+
				"bypass actor, so the restrictions apply to Burn too")
	}
	return out, nil
}

// isSelf requires an exact account match. A RepositoryRole, Team or
// OrganizationAdmin entry names a set, and Burn being inside it does not make
// the set equal to Burn.
func (p *Provider) isSelf(a BypassActor, who *Identity) bool {
	return who != nil && a.ActorID != nil && a.ActorType == who.Type && *a.ActorID == who.ID
}

func (p *Provider) identity(ctx context.Context) (*Identity, error) {
	var out Identity
	status, err := p.call(ctx, http.MethodGet, "/user", nil, &out)
	if err != nil {
		return nil, err
	}
	switch {
	case status != http.StatusOK:
		return nil, fmt.Errorf("the account endpoint answered %d, not 200", status)
	case out.ID == 0 || out.Type == "":
		return nil, fmt.Errorf("the account endpoint named no id or type")
	}
	return &out, nil
}

// maxRulesetPages bounds the enumeration so a server offering a next page
// forever cannot hold a dispatch open. At per_page 100 it covers 5000
// rulesets; a collection that has not ended by then is reported incomplete.
const maxRulesetPages = 50

// hasNextPage reports whether a link header still offers a next page.
//
// The URL is never dereferenced: only rel="next" is read, and the caller
// builds its own request against the host the destination guard bound.
// Documented: pagination is complete when "the link header no longer includes
// a link to the next page", and the header is omitted when all results fit on
// one page.
func hasNextPage(link string) bool {
	for _, part := range strings.Split(link, ",") {
		for _, attr := range strings.Split(part, ";")[1:] {
			switch strings.TrimSpace(attr) {
			case `rel="next"`, `rel=next`:
				return true
			}
		}
	}
	return false
}

// rulesets enumerates the repository's rulesets, parents included, then reads
// each one back individually, which is where bypass_actors can appear.
//
// The collection must be complete or it establishes nothing: a truncated
// enumeration is indistinguishable from a repository whose later pages are
// clean. An unreadable page, a malformed page, the page bound or a repeated
// ruleset id all return an error for the caller to record as unestablished.
//
// Documented: per_page max 100 (default 30), page default 1, includes_parents
// default true, response codes 200, 404 and 500. Inherited rulesets arrive in
// this same paginated collection.
func (p *Provider) rulesets(ctx context.Context, r repo) ([]Ruleset, error) {
	var listed []Ruleset
	seen := map[int64]int{}

	for page := 1; ; page++ {
		if page > maxRulesetPages {
			return nil, fmt.Errorf("the ruleset listing still offered a further page after %d "+
				"pages of %d, so the collection could not be enumerated completely",
				maxRulesetPages, perPage)
		}
		var batch []Ruleset
		status, link, err := p.callLinked(ctx, http.MethodGet,
			fmt.Sprintf("%s/rulesets?includes_parents=true&per_page=%d&page=%d",
				r.path(), perPage, page), nil, &batch)
		if err != nil {
			return nil, fmt.Errorf("page %d of the ruleset listing could not be read: %w", page, err)
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("page %d of the ruleset listing answered %d, not 200", page, status)
		}
		for _, set := range batch {
			if set.ID == 0 {
				// An entry Burn cannot name cannot be followed up, so its bypass list
				// can never be established.
				return nil, fmt.Errorf("page %d of the ruleset listing contains a ruleset with no "+
					"id, so its bypass list cannot be established", page)
			}
			if first, ok := seen[set.ID]; ok {
				// The same ruleset twice means the listing contradicts itself or
				// the collection moved while it was being paged. Neither is a
				// snapshot.
				return nil, fmt.Errorf("ruleset %d appears on page %d and again on page %d, so the "+
					"listing does not describe a single collection", set.ID, first, page)
			}
			seen[set.ID] = page
			listed = append(listed, set)
		}
		if !hasNextPage(link) {
			break
		}
	}

	for i := range listed {
		if listed[i].Bypass != nil || !listed[i].Applies() {
			continue
		}
		var one Ruleset
		s, err := p.call(ctx, http.MethodGet,
			r.path()+"/rulesets/"+strconv.FormatInt(listed[i].ID, 10)+"?includes_parents=true", nil, &one)
		if err != nil || s != http.StatusOK {
			// Withheld or unreadable: left nil, never read as an empty list.
			continue
		}
		if one.ID != listed[i].ID {
			// Adopting a different ruleset's bypass list would attribute one
			// ruleset's actors to another.
			return nil, fmt.Errorf("ruleset %d was read back and the response names ruleset %d",
				listed[i].ID, one.ID)
		}
		if one.Bypass != nil {
			listed[i].Bypass = one.Bypass
			if one.CurrentUserCanBypass != "" {
				listed[i].CurrentUserCanBypass = one.CurrentUserCanBypass
			}
		}
	}
	return listed, nil
}

// ErrNotIsolated means exclusive writer isolation was not established. It
// does not claim the branch is open.
var ErrNotIsolated = fmt.Errorf("%w: exclusive writer isolation is not established for the "+
	"operation branch", execute.ErrNotEligible)

// RequireWriterIsolation fails closed in every direction: missing
// restrictions, an unreadable answer, a withheld bypass list, an
// unidentifiable credential and a foreign bypass actor are all refusals.
// It runs before claiming and before any mutation, so a refusal leaves
// nothing behind.
func (p *Provider) RequireWriterIsolation(ctx context.Context, src gitops.Source, branch string) error {
	got, err := p.CheckWriterIsolation(ctx, src.RepoURL, branch)
	if err != nil {
		return fmt.Errorf("%w: %q could not be examined at all, so whether another writer can "+
			"change it is unknown: %v", ErrNotIsolated, sanitize(branch), err)
	}
	if !got.Restricted() {
		return fmt.Errorf("%w: %q is missing %v. Without them another writer can change what a "+
			"proposed pull request contains after Burn has written it. Configure a repository "+
			"ruleset over this branch pattern restricting creation, update, deletion and "+
			"non-fast-forward, with Burn's own identity as the only bypass actor",
			ErrNotIsolated, sanitize(branch), got.Missing)
	}
	if len(got.Foreign) > 0 {
		return fmt.Errorf("%w: %q is restricted and %d actor(s) other than Burn may bypass those "+
			"restrictions: %s. An actor that can bypass them can change what a proposed pull "+
			"request contains, so the restrictions do not isolate the branch",
			ErrNotIsolated, sanitize(branch), len(got.Foreign), strings.Join(got.Foreign, "; "))
	}
	if len(got.Unestablished) > 0 {
		return fmt.Errorf("%w: %q carries the four restrictions, and ACTIVE RESTRICTIONS ARE NOT "+
			"EXCLUSIVE ISOLATION. The following could not be established: %s. Burn does not treat "+
			"an unanswered question about a safety control as a satisfied one, and there is no "+
			"setting that makes it do so, so dispatch does not proceed",
			ErrNotIsolated, sanitize(branch), strings.Join(got.Unestablished, "; "))
	}
	return nil
}

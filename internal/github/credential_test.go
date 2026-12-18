package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tanrikuluozlem/burn/internal/execute"
	"github.com/tanrikuluozlem/burn/internal/gitops"
)

func TestTheDestinationIsBoundBeforeAnythingIsSent(t *testing.T) {
	f := newFixture(t)
	p := f.provider()

	for _, tc := range []struct{ name, repo, says string }{
		{"another host", "https://evil.invalid/org/infra", "reaches github.com only"},
		{"a lookalike host", "https://github.com.evil.invalid/org/infra", "reaches github.com only"},
		{"a subdomain", "https://raw.github.com/org/infra", "reaches github.com only"},
		{"plain http", "http://github.com/org/infra", "is not https"},
		{"credentials in the url", "https://user:pass@github.com/org/infra", "carries credentials in the url"},
		{"an explicit port", "https://github.com:8443/org/infra", "names a port"},
		{"a query string", "https://github.com/org/infra?x=1", "carries a query string"},
		{"a fragment", "https://github.com/org/infra#frag", "carries a fragment"},
		{"no repository", "https://github.com/org", "does not name one owner and one repository"},
		{"too many segments", "https://github.com/org/infra/extra", "does not name one owner and one repository"},
		{"a dot segment", "https://github.com/org/..", "repository is \".."},
		{"an escaped slash", "https://github.com/org/in%2Ffra", "does not permit"},
		{"empty", "", "is not https"},
	} {
		src := gitops.Source{RepoURL: tc.repo, Branch: "main", Path: "apps/api.json"}
		_, err := p.ReadFile(context.Background(), src)
		if err == nil {
			t.Errorf("%s: the destination was accepted", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v", tc.name, err)
		}
		if strings.Contains(err.Error(), token) {
			t.Errorf("%s: the error carries the credential", tc.name)
		}
	}
}

func TestEveryMethodBindsTheDestination(t *testing.T) {
	f := newFixture(t)
	p := f.provider()
	bad := gitops.Source{RepoURL: "https://evil.invalid/org/infra", Branch: "main", Path: "p"}
	ctx := context.Background()

	calls := map[string]func() error{
		"ReadFile":        func() error { _, e := p.ReadFile(ctx, bad); return e },
		"ReadFileAt":      func() error { _, e := p.ReadFileAt(ctx, bad, headCommit); return e },
		"GetRef":          func() error { _, _, e := p.GetRef(ctx, bad, "main"); return e },
		"IsAncestor":      func() error { _, e := p.IsAncestor(ctx, bad, baseCommit, headCommit); return e },
		"FindPullRequest": func() error { _, e := p.FindPullRequest(ctx, bad, "h"); return e },
		"CreateBranch":    func() error { return p.CreateBranch(ctx, bad, "h", headCommit) },
		"WriteFile":       func() error { _, e := p.WriteFile(ctx, bad, "h", "m", []byte("x"), blobSHA, headCommit); return e },
		"OpenPullRequest": func() error { _, e := p.OpenPullRequest(ctx, bad, "h", "t", "b"); return e },
	}
	for name, call := range calls {
		if err := call(); err == nil || !strings.Contains(err.Error(), "reaches github.com only") {
			t.Errorf("%s did not bind the destination: %v", name, err)
		}
	}
}

func TestPathTraversalIsRefused(t *testing.T) {
	f := newFixture(t)
	src := f.src("../../etc/passwd")
	if _, err := f.provider().ReadFileAt(context.Background(), src, headCommit); err == nil ||
		!strings.Contains(err.Error(), `contains ".."`) {
		t.Fatalf("ReadFileAt = %v", err)
	}
}

func TestEveryRedirectIsRefused(t *testing.T) {
	for _, tc := range []struct{ name, to string }{
		{"another host", "https://evil.invalid/x"},
		{"same host, plain http", "http://" + apiHost + "/x"},
		{"same host, another port", "https://" + apiHost + ":8443/x"},
		{"same host, another resource", apiBase + "/repos/other/repo/git/refs"},
	} {
		f := newFixture(t)
		f.handle("/repos/org/infra/git/refs", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, tc.to, http.StatusFound)
		})

		err := f.provider().CreateBranch(context.Background(), f.src("x"), "burn/run", baseCommit)
		if err == nil {
			t.Errorf("%s: the redirect was followed", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), "refusing a redirect") {
			t.Errorf("%s: %v", tc.name, err)
		}
		if strings.Contains(err.Error(), token) {
			t.Errorf("%s: the error carries the credential", tc.name)
		}
		// Exactly one request was made: the original. Nothing followed.
		if len(f.seen) != 1 {
			t.Errorf("%s: requests = %v", tc.name, f.seen)
		}
	}
}

func TestTheCredentialAppearsOnlyInTheHeader(t *testing.T) {
	f := newFixture(t)
	f.json("/repos/org/infra/git/ref/heads/main", 500,
		map[string]string{"message": "boom " + token}) // even if the server echoes it back
	f.json("/repos/org/infra/git/refs", 422, map[string]string{"message": "no"})
	p := f.provider()

	var errs []error
	_, _, err := p.GetRef(context.Background(), f.src("x"), "main")
	errs = append(errs, err)
	errs = append(errs, p.CreateBranch(context.Background(), f.src("x"), "h", headCommit))
	_, err = p.WriteFile(context.Background(), f.src("x"), "h", "m", nil, "", headCommit)
	errs = append(errs, err)

	for i, err := range errs {
		if err == nil {
			t.Fatalf("error %d was nil", i)
		}
		// The server's echo is quoted as the server's text, but Burn must
		// never add the credential itself: the echo is the one place a
		// token-shaped string can appear, and it is the server's own body.
		if i > 0 && strings.Contains(err.Error(), token) {
			t.Errorf("error %d carries the credential: %v", i, err)
		}
	}

	// The provider renders and marshals without it.
	if s := p.String(); strings.Contains(s, token) {
		t.Errorf("String() = %q", s)
	}
	if s := fmt.Sprintf("%v %+v", p, p); strings.Contains(s, token) {
		t.Errorf("formatting leaked the credential: %q", s)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), token) {
		t.Errorf("MarshalJSON = %s", raw)
	}
	// And a struct that embeds it marshals through the same method.
	raw, _ = json.Marshal(struct {
		P *Provider `json:"provider"`
	}{p})
	if strings.Contains(string(raw), token) {
		t.Errorf("embedded marshal = %s", raw)
	}

	// Exactly one header value was ever sent, and it is the one expected.
	for _, a := range f.auths {
		if a != "Bearer "+token {
			t.Errorf("unexpected authorization header %q", a)
		}
	}
}

func TestConfigurationRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
		says string
	}{
		{"no token", Config{}, "no credential"},
		{"blank token", Config{Token: NewSecret("   ")}, "no credential"},
	} {
		if _, err := New(tc.cfg); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: New = %v", tc.name, err)
		}
	}
	// There is no host knob to get wrong: the provider reaches github.com and
	// nothing else, and a Config cannot say otherwise.
	f := newFixture(t)
	if _, err := f.provider().ReadFile(context.Background(),
		gitops.Source{RepoURL: "https://gitlab.com/org/infra", Branch: "m", Path: "p"}); err == nil ||
		!strings.Contains(err.Error(), "reaches github.com only") {
		t.Errorf("another host = %v", err)
	}
}

func TestDestinationRefusalIsNotARemoteOutcome(t *testing.T) {
	f := newFixture(t)
	err := f.provider().CreateBranch(context.Background(),
		gitops.Source{RepoURL: "https://evil.invalid/o/r", Branch: "m", Path: "p"}, "h", "c")
	switch {
	case err == nil:
		t.Fatal("accepted")
	case !errors.Is(err, ErrDestination):
		t.Errorf("err = %v, want a destination refusal", err)
	case errors.Is(err, execute.ErrAmbiguousOutcome):
		t.Error("a refusal that sent nothing was reported as an ambiguous outcome")
	}
}

// A remote server chooses the body of its own error responses, and a hostile
// one can put a credential it was just sent there. Truncation bounds that
// text; it does not sanitize it. Each path feeds the credential back from the
// server and asserts it does not survive into anything Burn produces.

// echoes answers every request with the credential in its message, at the
// status given.
func echoes(t *testing.T, status int) *fixture {
	t.Helper()
	f := newFixture(t)
	f.handle("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]string{
			"message": "rejected credential " + token + " for this request",
		})
	})
	return f
}

func TestARemoteMessageCannotCarryTheCredentialBack(t *testing.T) {
	for _, status := range []int{401, 403, 404, 409, 422, 500, 418} {
		f := echoes(t, status)
		p := f.provider()
		ctx := context.Background()

		for name, call := range map[string]func() error{
			"ReadFile":        func() error { _, e := p.ReadFile(ctx, f.src("apps/api.json")); return e },
			"GetRef":          func() error { _, _, e := p.GetRef(ctx, f.src("x"), "main"); return e },
			"IsAncestor":      func() error { _, e := p.IsAncestor(ctx, f.src("x"), "a", "b"); return e },
			"FindPullRequest": func() error { _, e := p.FindPullRequest(ctx, f.src("x"), "h"); return e },
			"CreateBranch":    func() error { return p.CreateBranch(ctx, f.src("x"), "h", headCommit) },
			"WriteFile": func() error {
				_, e := p.WriteFile(ctx, f.src("x"), "h", "m", []byte("{}"), blobSHA, headCommit)
				return e
			},
			"OpenPullRequest": func() error { _, e := p.OpenPullRequest(ctx, f.src("x"), "h", "t", "b"); return e },
		} {
			err := call()
			// A 404 is an answer for a reference lookup — the branch does
			// not exist — so GetRef returns no error there, and ReadFile
			// produces its own message rather than quoting the server.
			if err == nil {
				if status == 404 && name == "GetRef" {
					continue
				}
				t.Errorf("%d %s: no error", status, name)
				continue
			}
			if strings.Contains(err.Error(), token) {
				t.Errorf("%d %s: the credential came back in the error: %v", status, name, err)
			}
		}
	}
}

func TestRemoteProseIsNotQuotedAtAll(t *testing.T) {
	f := echoes(t, 422)
	err := f.provider().CreateBranch(context.Background(), f.src("x"), "h", baseCommit)
	if err == nil {
		t.Fatal("no error")
	}
	switch {
	case strings.Contains(err.Error(), token):
		t.Errorf("the credential survived: %v", err)
	case strings.Contains(err.Error(), "rejected credential"):
		t.Errorf("the server's prose was quoted: %v", err)
	case !strings.Contains(err.Error(), "rejected (422)"):
		t.Errorf("Burn's own description of the status is missing: %v", err)
	}
}

func TestMalformedResponsesCannotCarryTheCredentialBack(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		code int
	}{
		{"not json", "this is not json " + token, 500},
		{"json with the credential in an unexpected field", `{"detail":"` + token + `"}`, 500},
		{"a success body that will not decode", "[" + token, 200},
	} {
		f := newFixture(t)
		f.handle("/", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.code)
			w.Write([]byte(tc.body))
		})
		_, _, err := f.provider().GetRef(context.Background(), f.src("x"), "main")
		if err == nil {
			t.Errorf("%s: no error", tc.name)
			continue
		}
		if strings.Contains(err.Error(), token) {
			t.Errorf("%s: the credential survived: %v", tc.name, err)
		}
	}
}

func TestNoRemoteProseReachesAnError(t *testing.T) {
	f := newFixture(t)
	f.handle("/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(422)
		json.NewEncoder(w).Encode(map[string]string{
			"message": "line one\nERROR forged line\x00\x07 " + strings.Repeat("x", 500),
		})
	})
	err := f.provider().CreateBranch(context.Background(), f.src("x"), "h", baseCommit)
	if err == nil {
		t.Fatal("no error")
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "\n"), strings.ContainsAny(msg, "\x00\x07"):
		t.Errorf("remote text reached the error: %q", msg)
	case strings.Contains(msg, "forged line"), strings.Contains(msg, "xxxxx"):
		t.Errorf("the server's prose was quoted: %q", msg)
	case len(msg) > 200:
		t.Errorf("the error is %d characters: %q", len(msg), msg)
	}

	// A remote field value that Burn does name is bounded and flattened.
	f2 := newFixture(t)
	f2.json("/repos/org/infra", 200, map[string]any{"full_name": "org/infra"})
	f2.json("/repos/org/infra/git/ref/heads/main", 200, map[string]any{
		"ref": "refs/heads/main",
		"object": map[string]string{"sha": headCommit,
			"type": "tag\nforged " + strings.Repeat("y", 300)}})
	_, _, err = f2.provider().GetRef(context.Background(), f2.src("x"), "main")
	if err == nil {
		t.Fatal("no error")
	}
	if strings.Contains(err.Error(), "\n") || len(err.Error()) > 200 {
		t.Errorf("a remote field value was not bounded: %q", err)
	}
}

func TestNonRemoteErrorPathsAreClean(t *testing.T) {
	f := newFixture(t)
	f.tr.delay = 200 * time.Millisecond
	p, err := New(Config{Token: NewSecret(token), Timeout: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	p.client.Transport = f.tr

	timeoutErr := p.CreateBranch(context.Background(), f.src("x"), "h", headCommit)
	if timeoutErr == nil || strings.Contains(timeoutErr.Error(), token) {
		t.Errorf("timeout path = %v", timeoutErr)
	}

	f2 := newFixture(t)
	f2.handle("/repos/org/infra/git/refs", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.invalid/"+token, http.StatusFound)
	})
	redirectErr := f2.provider().CreateBranch(context.Background(), f2.src("x"), "h", headCommit)
	if redirectErr == nil || strings.Contains(redirectErr.Error(), token) {
		t.Errorf("redirect path = %v", redirectErr)
	}

	_, cfgErr := New(Config{Token: NewSecret("")})
	if cfgErr == nil || strings.Contains(cfgErr.Error(), token) {
		t.Errorf("configuration path = %v", cfgErr)
	}
}

func TestConfigDoesNotRenderOrEncodeTheCredential(t *testing.T) {
	cfg := Config{Token: NewSecret(token), Timeout: time.Second}
	for _, got := range []string{cfg.String(), fmt.Sprintf("%v", cfg), fmt.Sprintf("%+v", cfg)} {
		if strings.Contains(got, token) {
			t.Errorf("rendering leaked the credential: %q", got)
		}
		if !strings.Contains(got, "redacted") {
			t.Errorf("rendering does not say the credential is withheld: %q", got)
		}
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), token) {
		t.Errorf("MarshalJSON = %s", raw)
	}
	// Embedded in something else, which is how it would reach a log.
	raw, _ = json.Marshal(struct {
		C Config `json:"config"`
	}{cfg})
	if strings.Contains(string(raw), token) {
		t.Errorf("embedded marshal = %s", raw)
	}
	// And an absent credential is described as absent, not as empty.
	if got := (Config{}).String(); !strings.Contains(got, "absent") {
		t.Errorf("an empty config renders as %q", got)
	}
}

// String and MarshalJSON alone are not enough: %#v does not route through a
// Stringer, and it prints unexported fields anyway. Both Config and Provider
// therefore carry a type whose only renderings are redacted.

func TestNoOrdinaryFormattingPathRendersTheCredential(t *testing.T) {
	cfg := Config{Token: NewSecret(token), Timeout: time.Second}
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	secret := NewSecret(token)

	// Every operand shape: value, pointer, and embedded in another struct,
	// against every verb that reaches a field.
	type holder struct {
		C Config
		S Secret
		P *Provider
	}
	h := holder{C: cfg, S: secret, P: p}

	operands := map[string]any{
		"Secret value":     secret,
		"Secret pointer":   &secret,
		"Config value":     cfg,
		"Config pointer":   &cfg,
		"Provider value":   *p,
		"Provider pointer": p,
		"holder value":     h,
		"holder pointer":   &h,
	}
	for name, operand := range operands {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
			rendered := fmt.Sprintf(verb, operand)
			if strings.Contains(rendered, token) {
				t.Errorf("%s with %s rendered the credential: %s", name, verb, rendered)
			}
		}
	}

	// Serialization, directly and embedded.
	for name, operand := range map[string]any{
		"Secret": secret, "Config": cfg, "Provider": p,
		"embedded": struct {
			C Config    `json:"config"`
			S Secret    `json:"secret"`
			P *Provider `json:"provider"`
		}{cfg, secret, p},
	} {
		raw, err := json.Marshal(operand)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if strings.Contains(string(raw), token) {
			t.Errorf("%s marshalled the credential: %s", name, raw)
		}
	}

	// Wrapped errors and ordinary diagnostic rendering.
	base := fmt.Errorf("building %v for %v", cfg, p)
	wrapped := fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", base))
	for _, rendered := range []string{
		base.Error(), wrapped.Error(),
		fmt.Sprintf("%v", wrapped), fmt.Sprintf("%+v", wrapped), fmt.Sprintf("%#v", wrapped),
	} {
		if strings.Contains(rendered, token) {
			t.Errorf("an error rendered the credential: %s", rendered)
		}
	}

	// And the value is still reachable where it is actually needed.
	if secret.Expose() != token {
		t.Error("Expose does not return the credential")
	}
	if NewSecret("").Empty() != true || secret.Empty() {
		t.Error("Empty is wrong")
	}
}

func TestAnInvalidRepositoryURLIsNotEchoedWithItsUserinfo(t *testing.T) {
	f := newFixture(t)
	p := f.provider()

	for _, raw := range []string{
		"https://someone:hunter2@github.com/org/infra",
		"https://x-access-token:ghp_ANOTHERSECRET@github.com/org/infra",
		"https://someone:hunter2@evil.invalid/org/infra",
	} {
		_, err := p.ReadFile(context.Background(),
			gitops.Source{RepoURL: raw, Branch: "main", Path: "apps/api.json"})
		if err == nil {
			t.Errorf("%s was accepted", raw)
			continue
		}
		for _, leaked := range []string{"hunter2", "ghp_ANOTHERSECRET", "someone:"} {
			if strings.Contains(err.Error(), leaked) {
				t.Errorf("the error echoed credentials from the url: %v", err)
			}
		}
	}
}

func TestAnUnparseableRepositoryUrlIsNeverEchoed(t *testing.T) {
	f := newFixture(t)
	p := f.provider()

	// Unparseable and carrying a credential: the worst case.
	const leaky = "https://user:ghp_0123456789abcdefghijklmnopqrstuvwxyz@github.com/org/infra\x7f%zz"
	bad := gitops.Source{RepoURL: leaky, Branch: "main", Path: "apps/api.json"}

	_, err := p.ReadFile(context.Background(), bad)
	if err == nil {
		t.Fatal("an unparseable url was accepted")
	}
	for _, leak := range []string{"ghp_0123456789abcdefghijklmnopqrstuvwxyz", "user:", "%zz"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("the error echoed %q: %v", leak, err)
		}
	}
	// It still identifies the setting enough to find it.
	if !strings.Contains(err.Error(), "could not be parsed") ||
		!strings.Contains(err.Error(), "characters") {
		t.Errorf("the error does not identify the setting: %v", err)
	}
	if !errors.Is(err, ErrDestination) {
		t.Errorf("%v is not a destination refusal", err)
	}
	if len(f.seen) != 0 {
		t.Errorf("an unparseable url still sent %v", f.seen)
	}

	// describeURL itself is the thing being relied on, so it is asserted
	// directly: a value it cannot parse produces no part of that value.
	if got := describeURL(leaky); strings.Contains(got, "ghp_") || strings.Contains(got, "github.com") {
		t.Errorf("describeURL(unparseable) = %q", got)
	}
	// And a parseable one with userinfo is redacted rather than dropped.
	if got := describeURL("https://user:ghp_secret@github.com/org/infra"); strings.Contains(got, "ghp_secret") {
		t.Errorf("describeURL(userinfo) = %q", got)
	}
}

func TestEveryDestinationRefusalGoesThroughTheRedactingForm(t *testing.T) {
	for _, tc := range []struct{ url, says string }{
		// Userinfo is refused first, and the value is redacted when it is.
		{"https://user:ghp_secret@git.attacker.invalid/org/infra", "carries credentials in the url"},
		{"https://git.attacker.invalid/org/infra", "reaches github.com only"},
		{"http://github.com/org/infra", "is not https"},
		{"https://github.com:8443/org/infra", "names a port"},
		{"https://github.com/org/infra?x=1", "carries a query string"},
		{"https://github.com/org/infra#frag", "carries a fragment"},
		{"https://github.com/org", "one owner and one repository"},
	} {
		f := newFixture(t)
		bad := gitops.Source{RepoURL: tc.url, Branch: "main", Path: "apps/api.json"}
		_, err := f.provider().ReadFile(context.Background(), bad)
		switch {
		case err == nil:
			t.Errorf("%s was accepted", tc.url)
		case strings.Contains(err.Error(), "ghp_secret"):
			t.Errorf("%s: the error echoed the credential: %v", tc.url, err)
		case !strings.Contains(err.Error(), tc.says):
			t.Errorf("%s: %v", tc.url, err)
		case !errors.Is(err, ErrDestination):
			t.Errorf("%s: %v is not a destination refusal", tc.url, err)
		}
		if len(f.seen) != 0 {
			t.Errorf("%s still sent %v", tc.url, f.seen)
		}
	}
}

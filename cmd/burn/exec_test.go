package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/tanrikuluozlem/burn/internal/gitops"
	"github.com/tanrikuluozlem/burn/internal/policy"
)

func execSubcommand(t *testing.T, name string) bool {
	t.Helper()
	for _, c := range rootCmd.Commands() {
		if c.Name() != "exec" {
			continue
		}
		if !c.Hidden {
			t.Error("exec is visible in help; the execution lifecycle is not a released interface")
		}
		for _, s := range c.Commands() {
			if s.Name() == name {
				return true
			}
		}
	}
	return false
}

func TestExecLifecycleIsRegistered(t *testing.T) {
	for _, name := range []string{
		"list", "show", "approve", "apply", "reconcile",
		"verify", "outcome", "rollback-approve", "rollback", "settle",
	} {
		if !execSubcommand(t, name) {
			t.Errorf("exec %s is not registered", name)
		}
	}
}

// Nothing in the lifecycle runs without somewhere to read records from and
// someone to attribute the decision to.
func TestExecConfigRequiresStateRootAndOperator(t *testing.T) {
	t.Setenv("USER", "")
	defer func() { execState, execOperator = "", "" }()

	execState, execOperator = "", "someone"
	if _, err := execConfig(); err == nil || !strings.Contains(err.Error(), "--state") {
		t.Errorf("missing state root accepted: %v", err)
	}
	execState, execOperator = t.TempDir(), ""
	if _, err := execConfig(); err == nil || !strings.Contains(err.Error(), "--operator") {
		t.Errorf("missing operator accepted: %v", err)
	}
}

// The credential is read from the environment and must not surface in the
// configuration a diagnostic would print.
func TestExecConfigDoesNotRenderTheCredential(t *testing.T) {
	const synthetic = "ghp_SYNTHETICcliCREDENTIAL0000000000000"
	t.Setenv("GITHUB_TOKEN", synthetic)
	defer func() { execState, execOperator = "", "" }()
	execState, execOperator = t.TempDir(), "operator@synthetic.invalid"

	cfg, err := execConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Token.Expose() != synthetic {
		t.Fatal("the credential was not read from the environment")
	}
	for _, s := range []string{
		"%v", "%+v", "%#v",
	} {
		if strings.Contains(fmt.Sprintf(s, cfg), synthetic) {
			t.Errorf("rendering %s carried the credential", s)
		}
	}
}

// A typo in an operator's policy file must be refused, not silently read as a
// permissive default.
func TestExecPolicyFileRefusesUnknownFields(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "policy.json")
	if err := os.WriteFile(good, []byte(`{"namespaces":["prod"],"min_replicas":2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "typo.json")
	if err := os.WriteFile(bad, []byte(`{"namespaces":["prod"],"min_replica":2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	defer func() { execState, execOperator, execPolicyPath = "", "", "" }()
	execState, execOperator = dir, "operator@synthetic.invalid"

	execPolicyPath = good
	cfg, err := execConfig()
	if err != nil {
		t.Fatalf("a valid policy was refused: %v", err)
	}
	if cfg.Policy.MinReplicas != 2 {
		t.Errorf("min replicas = %d", cfg.Policy.MinReplicas)
	}

	execPolicyPath = bad
	if _, err := execConfig(); err == nil {
		t.Error("a policy file with an unknown field was accepted")
	}
}

// Two JSON documents in one file means only the first is honoured. Refuse the
// file rather than apply a policy the operator believes they replaced.
func TestExecPolicyFileRefusesTrailingContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "policy.json")
	if err := os.WriteFile(path,
		[]byte(`{"min_replicas":2}`+"\n"+`{"min_replicas":0}`), 0o600); err != nil {
		t.Fatal(err)
	}
	defer func() { execState, execOperator, execPolicyPath = "", "", "" }()
	execState, execOperator, execPolicyPath = dir, "operator@synthetic.invalid", path

	if _, err := execConfig(); err == nil || !strings.Contains(err.Error(), "trailing content") {
		t.Errorf("a second document was accepted: %v", err)
	}
}

// An unrecognised --output would otherwise fall through to the table branch and
// print something the caller cannot parse.
func TestExecConfigRefusesAnUnknownOutputFormat(t *testing.T) {
	defer func() { execState, execOperator, execOutput = "", "", "table" }()
	execState, execOperator = t.TempDir(), "operator@synthetic.invalid"

	for _, format := range []string{"table", "json"} {
		execOutput = format
		if _, err := execConfig(); err != nil {
			t.Errorf("--output %s refused: %v", format, err)
		}
	}
	execOutput = "yaml"
	if _, err := execConfig(); err == nil || !strings.Contains(err.Error(), "yaml") {
		t.Errorf("--output yaml accepted: %v", err)
	}
}

func execFlag(t *testing.T, sub, flag string) bool {
	t.Helper()
	for _, c := range rootCmd.Commands() {
		if c.Name() != "exec" {
			continue
		}
		for _, s := range c.Commands() {
			if s.Name() == sub {
				return s.Flags().Lookup(flag) != nil
			}
		}
	}
	return false
}

// Approval is bound to the digest the operator inspected, and a rollback's
// artifacts are observed separately from the forward operation's.
func TestExecExposesDigestConfirmationAndRollbackReconciliation(t *testing.T) {
	if !execFlag(t, "approve", "digest") {
		t.Error("exec approve cannot confirm the inspected operation")
	}
	if !execFlag(t, "reconcile", "rollback") {
		t.Error("exec reconcile cannot observe a rollback")
	}
}

// The help text is the only description of these two files. If an example
// stopped loading, every operator following it would write an unusable file.
func TestExecDocumentedExamplesLoad(t *testing.T) {
	dir := t.TempDir()
	policyPath := filepath.Join(dir, "policy.json")
	mapPath := filepath.Join(dir, "repo-map.json")
	if err := os.WriteFile(policyPath, []byte(execPolicyExample), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mapPath, []byte(execMappingExample), 0o600); err != nil {
		t.Fatal(err)
	}
	defer func() { execState, execOperator, execPolicyPath, execMapPath = "", "", "", "" }()
	execState, execOperator = dir, "operator@synthetic.invalid"
	execPolicyPath, execMapPath = policyPath, mapPath

	cfg, err := execConfig()
	if err != nil {
		t.Fatalf("a documented example does not load: %v", err)
	}
	if len(cfg.Policy.Namespaces) != 1 || cfg.Policy.MinReplicas != 2 || !cfg.Policy.RequirePDB {
		t.Errorf("the policy example decoded to %+v", cfg.Policy)
	}
	if len(cfg.Mapping.Rules) != 1 {
		t.Fatalf("the mapping example decoded to %+v", cfg.Mapping)
	}
	if err := cfg.Mapping.Validate(); err != nil {
		t.Errorf("the documented mapping is not valid: %v", err)
	}
	if cfg.Mapping.Rules[0].Workload.Name != "api" {
		t.Errorf("rule = %+v", cfg.Mapping.Rules[0])
	}
	if cfg.Mapping.Rules[0].Expect.Application != "shop" {
		t.Errorf("the documented ownership expectation did not decode: %+v", cfg.Mapping.Rules[0].Expect)
	}
	// Every field of each struct must appear, or the example documents a subset.
	for _, field := range []string{
		"namespaces", "kinds", "max_reduction_percent", "min_replicas", "require_pdb", "allow_hpa",
	} {
		if !strings.Contains(execPolicyExample, `"`+field+`"`) {
			t.Errorf("the policy example omits %s", field)
		}
	}
	for _, field := range []string{"rules", "workload", "namespace", "kind", "name",
		"source", "repo_url", "branch", "path", "expect", "controller", "application"} {
		if !strings.Contains(execMappingExample, `"`+field+`"`) {
			t.Errorf("the mapping example omits %s", field)
		}
	}
}

// --output json is a persistent flag on every exec subcommand, so every
// command that reports an outcome must produce something a caller can parse.
// Prose on stdout under --output json is unusable output, not a cosmetic flaw.
func TestExecResultsAreMachineReadableWhenJSONIsAsked(t *testing.T) {
	defer func() { execOutput, execStdout = "table", os.Stdout }()

	for _, tc := range []struct {
		name  string
		value any
		human string
		args  []any
		field string
	}{
		{"approve", map[string]any{"run": "abc", "operation_digest": "d1"},
			"approved %s", []any{"abc"}, "operation_digest"},
		{"apply", map[string]any{"status": "dispatched", "pr_url": "https://x/1"},
			"dispatched: %s", []any{"dispatched"}, "status"},
		{"rollback-approve", map[string]any{"run": "abc", "rollback_operation_digest": "d2"},
			"rollback approved for %s", []any{"abc"}, "rollback_operation_digest"},
		{"rollback", map[string]any{"status": "dispatched"},
			"rollback dispatched: %s", []any{"dispatched"}, "status"},
		{"settle", map[string]any{"status": "merged"},
			"rollback is now %s", []any{"merged"}, "status"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			execStdout = &out

			execOutput = "json"
			if err := emit(tc.value, tc.human, tc.args...); err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatalf("--output json produced something unparseable (%q): %v", out.String(), err)
			}
			if _, ok := got[tc.field]; !ok {
				t.Errorf("the json result omits %q: %v", tc.field, got)
			}

			out.Reset()
			execOutput = "table"
			if err := emit(tc.value, tc.human, tc.args...); err != nil {
				t.Fatal(err)
			}
			if json.Valid(out.Bytes()) {
				t.Errorf("the table form emitted json: %q", out.String())
			}
			if !strings.HasSuffix(out.String(), "\n") {
				t.Errorf("the table form does not end in a newline: %q", out.String())
			}
		})
	}
}

// Nothing in the lifecycle writes a result anywhere but through execStdout,
// so a caller redirecting stdout receives all of it and tests can read it back.
func TestExecWritesEveryResultThroughOneWriter(t *testing.T) {
	src, err := os.ReadFile("exec.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, direct := range []string{"fmt.Printf(", "fmt.Println(", "fmt.Print("} {
		if strings.Contains(string(src), direct) {
			t.Errorf("exec.go writes to stdout directly with %s", direct)
		}
	}
}

// The digest is required at the boundary; the CLI says so too, so an operator
// is told what is missing before a request is made rather than after.
func TestExecApproveRequiresTheDigestFlag(t *testing.T) {
	for _, c := range rootCmd.Commands() {
		if c.Name() != "exec" {
			continue
		}
		for _, sub := range c.Commands() {
			if sub.Name() != "approve" {
				continue
			}
			f := sub.Flags().Lookup("digest")
			if f == nil {
				t.Fatal("exec approve has no --digest flag")
			}
			if f.Annotations[cobra.BashCompOneRequiredFlag] == nil {
				t.Error("--digest is not marked required on exec approve")
			}
			return
		}
	}
	t.Fatal("exec approve is not registered")
}

// Anything after the first document would be read by nobody. Decoder.More is
// not enough on its own: it reports false for a stray closing delimiter, so
// the check is for EOF.
func TestExecConfigFileRequiresEOFAfterTheDocument(t *testing.T) {
	dir := t.TempDir()
	write := func(t *testing.T, body string) string {
		t.Helper()
		path := filepath.Join(dir, "config.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	for name, body := range map[string]string{
		"unmatched closing brace":   `{"min_replicas":2}}`,
		"unmatched closing bracket": `{"min_replicas":2}]`,
		"stray comma":               `{"min_replicas":2},`,
		"stray colon":               `{"min_replicas":2}:`,
		"a second document":         `{"min_replicas":2} {"min_replicas":0}`,
		"trailing text":             `{"min_replicas":2} nonsense`,
		"a trailing array":          `{"min_replicas":2} []`,
		"a trailing scalar":         `{"min_replicas":2} 0`,
	} {
		t.Run(name, func(t *testing.T) {
			var cfg policy.Config
			err := readJSONFile(write(t, body), &cfg)
			if err == nil {
				t.Fatalf("accepted: %s", body)
			}
			if !strings.Contains(err.Error(), "trailing content") {
				t.Errorf("the refusal does not say why: %v", err)
			}
		})
	}

	// Whitespace after the document is not content.
	for name, body := range map[string]string{
		"a trailing newline": "{\"min_replicas\":2}\n",
		"blank lines":        "{\"min_replicas\":2}\n\n  \t\n",
		"no trailing byte":   `{"min_replicas":2}`,
		"leading whitespace": "\n  {\"min_replicas\":2}\n",
	} {
		t.Run(name, func(t *testing.T) {
			var cfg policy.Config
			if err := readJSONFile(write(t, body), &cfg); err != nil {
				t.Errorf("refused: %v", err)
			}
			if cfg.MinReplicas != 2 {
				t.Errorf("min replicas = %d", cfg.MinReplicas)
			}
		})
	}
}

// Swept rather than listed: only whitespace may follow the document, and a
// fixed list of rejected forms cannot say that.
func TestExecConfigFileAcceptsOnlyWhitespaceAfterTheDocument(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.json")

	isSpace := func(b byte) bool {
		return b == ' ' || b == '\t' || b == '\n' || b == '\r'
	}
	for b := 0; b < 128; b++ {
		body := `{"min_replicas":2}` + string(rune(b))
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		var cfg policy.Config
		err := readJSONFile(path, &cfg)
		switch {
		case isSpace(byte(b)) && err != nil:
			t.Errorf("whitespace byte %d refused: %v", b, err)
		case !isSpace(byte(b)) && err == nil:
			t.Errorf("trailing byte %d (%q) accepted", b, string(rune(b)))
		}
	}
}

// Decoded into the type the flag uses, so the refusal comes from the trailing
// bracket rather than from a stand-in's shape.
func TestExecMappingFileRejectsTrailingContentToo(t *testing.T) {
	dir := t.TempDir()
	write := func(t *testing.T, body string) string {
		t.Helper()
		path := filepath.Join(dir, "repo-map.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	var good gitops.Config
	if err := readJSONFile(write(t, execMappingExample), &good); err != nil {
		t.Fatalf("the documented mapping does not load: %v", err)
	}
	if len(good.Rules) != 1 || good.Rules[0].Workload.Name != "api" {
		t.Fatalf("mapping = %+v", good)
	}
	if err := good.Validate(); err != nil {
		t.Fatalf("the documented mapping is not valid: %v", err)
	}

	var trailing gitops.Config
	err := readJSONFile(write(t, execMappingExample+"]"), &trailing)
	if err == nil {
		t.Fatal("a trailing bracket on the mapping file was accepted")
	}
	if !strings.Contains(err.Error(), "trailing content") {
		t.Errorf("refused for the wrong reason: %v", err)
	}
}

// Withdrawal is part of the operator lifecycle and must be reachable.
func TestExecWithdrawIsRegistered(t *testing.T) {
	if !execSubcommand(t, "withdraw") {
		t.Error("exec withdraw is not registered")
	}
}

package agent

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/tanrikuluozlem/burn/internal/collector"
	"github.com/tanrikuluozlem/burn/internal/plan"
)

// ErrUnavailable reports that the tool's integration is not configured.
var ErrUnavailable = errors.New("tool unavailable")

// RFC 1123 names: a namespace is a label, a workload name is a subdomain.
const (
	maxNamespaceLen = 63
	maxNameLen      = 253
)

// The schema advertises these same expressions.
const (
	reDNSLabel     = `[a-z0-9]([-a-z0-9]*[a-z0-9])?`
	reDNSSubdomain = reDNSLabel + `(\.` + reDNSLabel + `)*`
)

var (
	dnsLabel     = regexp.MustCompile(`^` + reDNSLabel + `$`)
	dnsSubdomain = regexp.MustCompile(`^` + reDNSSubdomain + `$`)
)

// Validation errors name the tool, the field and the rule, never the value.
type validator interface {
	validate() error
}

type AnalyzeInput struct {
	Namespace string `json:"namespace,omitempty"`
	Period    string `json:"period,omitempty"`
}

func (in *AnalyzeInput) validate() error {
	if err := checkNamespace(toolAnalyze, in.Namespace); err != nil {
		return err
	}
	return checkPeriod(toolAnalyze, in.Period)
}

type SpotInput struct {
	Period string `json:"period,omitempty"`
}

func (in *SpotInput) validate() error { return checkPeriod(toolSpot, in.Period) }

type ReconcileInput struct {
	Provider string `json:"provider,omitempty"`
	Days     int    `json:"days,omitempty"`
}

func (in *ReconcileInput) validate() error {
	switch in.Provider {
	case "", providerAWS, providerAzure:
	default:
		return fmt.Errorf("%s: provider must be %q or %q", toolReconcile, providerAWS, providerAzure)
	}
	// Zero reaches the existing default.
	if in.Days < 0 || in.Days > maxReconcileDays {
		return fmt.Errorf("%s: days must be between 1 and %d", toolReconcile, maxReconcileDays)
	}
	return nil
}

// An empty name selects the same default as omitting the key.
func checkNamespace(tool, ns string) error {
	if ns == "" || (len(ns) <= maxNamespaceLen && dnsLabel.MatchString(ns)) {
		return nil
	}
	return fmt.Errorf("%s: namespace must be a DNS label of at most %d characters", tool, maxNamespaceLen)
}

func checkWorkloadName(tool, name string) error {
	if name == "" || (len(name) <= maxNameLen && dnsSubdomain.MatchString(name)) {
		return nil
	}
	return fmt.Errorf("%s: name must be a DNS subdomain of at most %d characters", tool, maxNameLen)
}

// Both rules matter: the regex admits 0d, PeriodToDays admits 0.5d and 10000d.
func checkPeriod(tool, period string) error {
	if period == "" {
		return nil
	}
	if !validPeriod.MatchString(period) || collector.PeriodToDays(period) <= 0 {
		return fmt.Errorf("%s: period must be a positive duration of at most four digits, such as 7d", tool)
	}
	return nil
}

type Investigator interface {
	Analyze(ctx context.Context, in AnalyzeInput) ([]plan.Evidence, error)
	SpotReadiness(ctx context.Context, in SpotInput) ([]plan.Evidence, error)
	Reconcile(ctx context.Context, in ReconcileInput) ([]plan.Evidence, error)
}

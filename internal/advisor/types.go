package advisor

import "time"

type Category string

type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityHigh     Severity = "high"
	SeverityMedium   Severity = "medium"
	SeverityLow      Severity = "low"
)

type Recommendation struct {
	ID                string   `json:"id"`
	Category          Category `json:"category"`
	Severity          Severity `json:"severity"`
	Title             string   `json:"title"`
	Description       string   `json:"description"`
	Action            string   `json:"action"`
	EstimatedSavings  float64  `json:"estimated_savings"`
	AffectedResources []string `json:"affected_resources"`
}

type Report struct {
	Recommendations       []Recommendation `json:"recommendations"`
	Summary               string           `json:"summary"`
	TotalPotentialSavings float64          `json:"total_potential_savings"`
	SpotSavings           float64          `json:"spot_savings,omitempty"`
	ConsolidationSavings  float64          `json:"consolidation_savings,omitempty"`
	RightSizingSavings    float64          `json:"rightsizing_savings,omitempty"`
	GeneratedAt           time.Time        `json:"generated_at"`
	ModelUsed             string           `json:"model_used"`
	TokensUsed            int              `json:"tokens_used"`
	// SpotSavingsPartial counts only workloads whose cost was established.
	SpotSavingsPartial bool `json:"spot_savings_partial,omitempty"`
}

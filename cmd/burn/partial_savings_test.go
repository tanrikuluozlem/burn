package main

import "testing"

// The marker distinguishes a partial aggregate from a complete one, including
// when the amount is zero.
func TestPartialSuffixMarksOnlyPartialAggregates(t *testing.T) {
	if got := partialSuffix(false); got != "" {
		t.Errorf("a complete aggregate was qualified: %q", got)
	}
	got := partialSuffix(true)
	if got == "" {
		t.Fatal("a partial aggregate carried no marker")
	}
	for _, want := range []string{"partial", "unestablished"} {
		if !contains(got, want) {
			t.Errorf("marker %q does not say %q", got, want)
		}
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

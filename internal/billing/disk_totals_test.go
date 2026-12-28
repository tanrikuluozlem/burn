package billing

import (
	"math"
	"testing"
)

// Every disk counts once in actual, and only a matched disk has an estimate.
func TestDiskTotalsCountEveryDiskExactlyOnce(t *testing.T) {
	matched := []DiskReconciliation{
		{DiskName: "vol-a", EstimatedCost: 9, ActualCost: 10, MatchMethod: "volume-id"},
		{DiskName: "vol-os", ActualCost: 6, MatchMethod: "os-disk"},
	}
	orphaned := []DiskReconciliation{
		{DiskName: "vol-stray", ActualCost: 30, IsOrphaned: true, MatchMethod: "unmatched"},
	}
	unverified := []DiskReconciliation{
		{DiskName: "vol-unknown", ActualCost: 12, MatchMethod: "unverified"},
	}

	est, actual := diskTotals(matched, orphaned, unverified)
	if math.Abs(actual-58) > 0.0001 {
		t.Errorf("actual = %v, want 58 (10+6+30+12, each once)", actual)
	}
	if math.Abs(est-9) > 0.0001 {
		t.Errorf("estimated = %v, want 9: only a matched disk has one", est)
	}
}

// Withholding a verdict moves a disk between groups, not the money.
func TestDiskTotalsAreTheSameWhereverTheDiskSits(t *testing.T) {
	d := DiskReconciliation{DiskName: "vol-x", ActualCost: 25}
	asOrphan := d
	asOrphan.IsOrphaned, asOrphan.MatchMethod = true, "unmatched"
	asUnverified := d
	asUnverified.MatchMethod = "unverified"

	_, orphanActual := diskTotals(nil, []DiskReconciliation{asOrphan}, nil)
	_, unverifiedActual := diskTotals(nil, nil, []DiskReconciliation{asUnverified})
	if orphanActual != unverifiedActual {
		t.Errorf("the same disk totalled %v as orphaned and %v as unverified",
			orphanActual, unverifiedActual)
	}
	if orphanActual != 25 {
		t.Errorf("actual = %v, want 25", orphanActual)
	}
}

// An unverified disk has no estimate, so none may be fabricated for it.
func TestUnverifiedDisksContributeNoEstimate(t *testing.T) {
	est, actual := diskTotals(nil, nil, []DiskReconciliation{
		{DiskName: "vol-a", ActualCost: 12, MatchMethod: "unverified"},
		{DiskName: "vol-b", ActualCost: 8, MatchMethod: "unverified"},
	})
	if est != 0 {
		t.Errorf("estimated = %v, want 0", est)
	}
	if actual != 20 {
		t.Errorf("actual = %v, want 20", actual)
	}
}

func TestDiskTotalsOfNothingAreZero(t *testing.T) {
	if est, actual := diskTotals(nil, nil, nil); est != 0 || actual != 0 {
		t.Errorf("est=%v actual=%v, want 0 and 0", est, actual)
	}
}

package billing

import (
	"testing"

	"github.com/tanrikuluozlem/burn/internal/collector"
)

const (
	attachedDisk = "vol-0attached"
	strayDisk    = "vol-0stray"
	osDisk       = "aks-pool-vmss000000_OsDisk_1"
)

func billedDisks() map[string]*AggregatedCost {
	return map[string]*AggregatedCost{
		attachedDisk: {TotalCost: 12},
		strayDisk:    {TotalCost: 30},
		osDisk:       {TotalCost: 6},
	}
}

func boundPVC() []collector.PVCInfo {
	return []collector.PVCInfo{{
		Name: "data", Namespace: "prod", StorageClass: "gp3",
		RequestedBytes: 10 << 30, CloudDiskID: attachedDisk,
	}}
}

var clusterNodes = []string{"aks-pool-vmss000000"}

func degraded(set func(*collector.Discovery)) collector.Discovery {
	d := fullyRead()
	set(&d)
	return d
}

// Every billed volume lands in exactly one bucket and keeps its cost, or the
// totals stop matching the bill.
func TestEveryBilledDiskIsAccountedForExactlyOnce(t *testing.T) {
	for name, d := range map[string]collector.Discovery{
		"complete":    fullyRead(),
		"pvc-failed":  degraded(func(d *collector.Discovery) { d.PVCs = collector.ReadFailed }),
		"pvc-partial": degraded(func(d *collector.Discovery) { d.PVCs = collector.ReadPartial }),
		"pv-failed":   degraded(func(d *collector.Discovery) { d.PVs = collector.ReadFailed }),
	} {
		t.Run(name, func(t *testing.T) {
			matched, orphaned, unverified := MatchDisksToPVCs(
				boundPVC(), nil, billedDisks(), clusterNodes, 30, d)

			seen := map[string]int{}
			var total float64
			for _, group := range [][]DiskReconciliation{matched, orphaned, unverified} {
				for _, r := range group {
					seen[r.DiskName]++
					total += r.ActualCost
				}
			}
			for _, want := range []string{attachedDisk, strayDisk, osDisk} {
				if seen[want] != 1 {
					t.Errorf("%s appears %d times, want exactly 1", want, seen[want])
				}
			}
			if len(seen) != 3 {
				t.Errorf("accounted for %d disks, want 3", len(seen))
			}
			// 12 + 30 + 6 over 30 days, carried to a month.
			if wantTotal := 48.0 / 30 * DaysPerMonth; total < wantTotal-0.01 || total > wantTotal+0.01 {
				t.Errorf("actual cost total = %.2f, want %.2f", total, wantTotal)
			}
		})
	}
}

// A clean read must still call a stray volume what it is.
func TestCompleteDiscoveryStillConfirmsOrphans(t *testing.T) {
	matched, orphaned, unverified := MatchDisksToPVCs(
		boundPVC(), nil, billedDisks(), clusterNodes, 30, fullyRead())

	if len(unverified) != 0 {
		t.Fatalf("a complete read produced unverified disks: %+v", unverified)
	}
	if len(orphaned) != 1 || orphaned[0].DiskName != strayDisk {
		t.Fatalf("orphaned = %+v, want just %s", orphaned, strayDisk)
	}
	if !orphaned[0].IsOrphaned || orphaned[0].MatchMethod != "unmatched" {
		t.Errorf("the orphan verdict was lost: %+v", orphaned[0])
	}
	if len(matched) != 2 {
		t.Fatalf("matched = %+v, want the bound claim and the OS disk", matched)
	}
}

// An incomplete read withholds the verdict but keeps the spend, and leaves
// nothing readable as attached or as recoverable savings.
func TestIncompleteDiscoveryWithholdsTheOrphanVerdict(t *testing.T) {
	for name, d := range map[string]collector.Discovery{
		"pvc-failed":  degraded(func(d *collector.Discovery) { d.PVCs = collector.ReadFailed }),
		"pvc-partial": degraded(func(d *collector.Discovery) { d.PVCs = collector.ReadPartial }),
		"pv-failed":   degraded(func(d *collector.Discovery) { d.PVs = collector.ReadFailed }),
		"pv-partial":  degraded(func(d *collector.Discovery) { d.PVs = collector.ReadPartial }),
	} {
		t.Run(name, func(t *testing.T) {
			_, orphaned, unverified := MatchDisksToPVCs(
				boundPVC(), nil, billedDisks(), clusterNodes, 30, d)

			if len(orphaned) != 0 {
				t.Errorf("an incomplete read confirmed orphans: %+v", orphaned)
			}
			if len(unverified) == 0 {
				t.Fatal("the unaccounted volume disappeared from the report")
			}
			for _, r := range unverified {
				if r.IsOrphaned {
					t.Errorf("%s carries the orphan verdict", r.DiskName)
				}
				if r.PVCName != "" || r.PVCNamespace != "" {
					t.Errorf("%s reads as attached to %s/%s", r.DiskName, r.PVCNamespace, r.PVCName)
				}
				if r.EstimatedCost != 0 || r.Difference != 0 || r.DiffPercent != 0 {
					t.Errorf("%s carries a variance it has no estimate for: %+v", r.DiskName, r)
				}
				if r.ActualCost <= 0 {
					t.Errorf("%s lost its billed cost", r.DiskName)
				}
				if r.MatchMethod != "unverified" {
					t.Errorf("%s match method = %q", r.DiskName, r.MatchMethod)
				}
			}
		})
	}
}

// A claim read before the listing failed still accounts for its volume, and an
// OS disk is identified from the node list, which disk discovery never touches.
func TestEstablishedAssociationsSurviveAnIncompleteRead(t *testing.T) {
	matched, _, unverified := MatchDisksToPVCs(boundPVC(), nil, billedDisks(), clusterNodes, 30,
		degraded(func(d *collector.Discovery) { d.PVCs = collector.ReadPartial }))

	byName := map[string]DiskReconciliation{}
	for _, r := range matched {
		byName[r.DiskName] = r
	}
	if got, ok := byName[attachedDisk]; !ok {
		t.Error("the volume whose claim was read is no longer matched")
	} else if got.PVCName != "data" || got.MatchMethod != "volume-id" {
		t.Errorf("the established association changed: %+v", got)
	}
	if got, ok := byName[osDisk]; !ok {
		t.Error("the OS disk is no longer identified")
	} else if got.MatchMethod != "os-disk" {
		t.Errorf("os disk match method = %q", got.MatchMethod)
	}
	for _, r := range unverified {
		if r.DiskName == attachedDisk || r.DiskName == osDisk {
			t.Errorf("%s was demoted to unverified despite its own evidence", r.DiskName)
		}
	}
}

// An unset discovery record is not an established one.
func TestTheZeroDiscoveryConfirmsNoDiskOrphan(t *testing.T) {
	var zero collector.Discovery
	if zero.DisksEstablished() {
		t.Fatal("an unset discovery record claimed disks were established")
	}
	_, orphaned, unverified := MatchDisksToPVCs(boundPVC(), nil, billedDisks(), clusterNodes, 30, zero)
	if len(orphaned) != 0 || len(unverified) == 0 {
		t.Errorf("orphaned=%+v unverified=%+v", orphaned, unverified)
	}
}

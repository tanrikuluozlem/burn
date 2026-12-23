package billing

import (
	"testing"

	"github.com/tanrikuluozlem/burn/internal/collector"
)

const (
	ingHost = "k8s-prod-web.elb.amazonaws.com"
	svcHost = "a1b2-gw.elb.amazonaws.com"
)

func billedBoth() map[string]*AggregatedCost {
	return map[string]*AggregatedCost{
		ingHost: {TotalCost: 30},
		svcHost: {TotalCost: 25},
	}
}

func clusterLBs() []collector.LBServiceInfo {
	return []collector.LBServiceInfo{
		{Name: "web", Namespace: "prod", Hostname: ingHost},
		{Name: "gw", Namespace: "prod", Hostname: svcHost},
	}
}

func partial(d collector.Discovery, set func(*collector.Discovery)) collector.Discovery {
	set(&d)
	return d
}

// A billed load balancer with no counterpart is an orphan only when every
// cluster one was seen. Otherwise the cost is reported and the verdict
// withheld: nothing separates an orphan from one Burn did not read.
func TestUnreadDiscoveryWithholdsTheOrphanVerdict(t *testing.T) {
	for name, set := range map[string]func(*collector.Discovery){
		"ingresses-failed":  func(d *collector.Discovery) { d.Ingresses = collector.ReadFailed },
		"ingresses-partial": func(d *collector.Discovery) { d.Ingresses = collector.ReadPartial },
		"services-failed":   func(d *collector.Discovery) { d.Services = collector.ReadFailed },
		"services-partial":  func(d *collector.Discovery) { d.Services = collector.ReadPartial },
	} {
		t.Run(name, func(t *testing.T) {
			// The cluster side lost the ingress-backed one, as a failed read does.
			_, unmatched := MatchLBsToServices(clusterLBs()[1:], nil, billedBoth(), 30,
				partial(fullyRead(), set))
			if len(unmatched) != 1 {
				t.Fatalf("unmatched = %d, want 1", len(unmatched))
			}
			got := unmatched[0]
			if got.IsOrphaned {
				t.Error("an unread discovery still produced a confirmed orphan")
			}
			if got.MatchMethod != "unverified" {
				t.Errorf("match method = %q, want %q", got.MatchMethod, "unverified")
			}
			if got.ActualCost <= 0 {
				t.Error("the billed cost was dropped; spend must still be reported")
			}
		})
	}
}

// An association from a listing that completed survives a failure elsewhere.
func TestMatchesSurviveAnIncompleteRead(t *testing.T) {
	matched, _ := MatchLBsToServices(clusterLBs()[1:], nil, billedBoth(), 30,
		partial(fullyRead(), func(d *collector.Discovery) { d.Ingresses = collector.ReadFailed }))
	if len(matched) != 1 || matched[0].LBName != svcHost {
		t.Fatalf("matched = %+v, want the service-discovered load balancer kept", matched)
	}
	if matched[0].IsOrphaned {
		t.Error("a matched load balancer was marked orphaned")
	}
}

// A clean read still calls a genuine orphan one.
func TestACompleteReadStillConfirmsOrphans(t *testing.T) {
	_, unmatched := MatchLBsToServices(clusterLBs()[1:], nil, billedBoth(), 30, fullyRead())
	if len(unmatched) != 1 {
		t.Fatalf("unmatched = %d, want 1", len(unmatched))
	}
	if !unmatched[0].IsOrphaned || unmatched[0].MatchMethod != "unmatched" {
		t.Errorf("a clean read did not confirm the orphan: %+v", unmatched[0])
	}
}

// An unfilled discovery record is not an established one: a caller that
// forgets must fail closed rather than publish an orphan.
func TestTheZeroDiscoveryIsNotEstablished(t *testing.T) {
	var zero collector.Discovery
	if zero.LoadBalancersEstablished() {
		t.Fatal("an unset discovery record claimed to be established")
	}
	_, unmatched := MatchLBsToServices(clusterLBs()[1:], nil, billedBoth(), 30, zero)
	if len(unmatched) != 1 || unmatched[0].IsOrphaned {
		t.Errorf("an unset discovery record produced %+v", unmatched)
	}
}

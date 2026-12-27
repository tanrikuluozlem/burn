package analyzer

import (
	"context"
	"log/slog"
	"math"
	"sort"
	"time"

	"github.com/tanrikuluozlem/burn/internal/collector"
	"github.com/tanrikuluozlem/burn/internal/pricing"
)

const (
	hoursPerMonth    = 730.0
	highIdlePercent  = 0.4
	maxPodEfficiency = 10
)

type Analyzer struct {
	pricing pricing.Provider
}

func New(p pricing.Provider) *Analyzer {
	return &Analyzer{pricing: p}
}

func (a *Analyzer) Analyze(ctx context.Context, info *collector.ClusterInfo) (*CostReport, error) {
	hasPrometheus := hasPrometheusMetrics(info.Nodes)

	report := &CostReport{
		GeneratedAt:   time.Now().UTC(),
		TotalNodes:    info.TotalNodes,
		TotalPods:     info.TotalPods,
		Nodes:         make([]NodeCost, 0, len(info.Nodes)),
		MetricsSource: "requests",
	}
	if hasPrometheus {
		report.MetricsSource = "prometheus"
	}

	idleEstablished := info.Discovery.IdleEstablished()
	if idleEstablished {
		report.WasteAnalysis = &WasteAnalysis{}
	}

	var totalHourly float64
	var totalIdleHourly float64
	var skipped int
	var allPods []PodEfficiency

	for _, node := range info.Nodes {
		nc, pods, err := a.calculateNodeCost(ctx, node, hasPrometheus, idleEstablished)
		if err != nil {
			slog.Warn("failed to calculate node cost",
				"node", node.Name,
				"instance_type", node.InstanceType,
				"error", err,
			)
			skipped++
			continue
		}

		totalHourly += nc.HourlyPrice
		report.Nodes = append(report.Nodes, nc)
		allPods = append(allPods, pods...)

		if nc.IdlePercent == nil {
			continue
		}
		totalIdleHourly += *nc.IdleCostHourly

		if *nc.IdlePercent >= highIdlePercent {
			report.WasteAnalysis.UnderutilizedNodes = append(
				report.WasteAnalysis.UnderutilizedNodes,
				UnderutilizedNode{
					Name:           nc.Name,
					IdlePercent:    *nc.IdlePercent,
					IdleCost:       *nc.IdleCostMonthly,
					Recommendation: recommendationFor(nc, *nc.IdlePercent),
				},
			)
			if !nc.IsSpot {
				report.WasteAnalysis.PotentialSavings += nc.MonthlyPrice
			}
		}
	}

	if idleEstablished && len(report.Nodes) < 2 {
		report.WasteAnalysis.PotentialSavings = 0
	}

	report.HourlyCost = totalHourly
	report.MonthlyCost = totalHourly * hoursPerMonth
	if idleEstablished {
		idle := totalIdleHourly * hoursPerMonth
		report.TotalIdleCost = &idle
	}
	report.SkippedNodes = skipped
	report.AllPods = allPods

	pvCosts := calculatePVCosts(ctx, info.PVCs, a.pricing)
	report.PVCosts = pvCosts
	for _, pv := range pvCosts {
		report.TotalPVCost += pv.MonthlyCost
	}

	lbCosts := calculateLBCosts(info.LoadBalancers, a.pricing)
	report.LBCosts = lbCosts
	for _, lb := range lbCosts {
		report.TotalLBCost += lb.MonthlyCost
	}

	// TODO: network cost needs traffic classification (zone/region/internet)
	report.NetworkCost = NetworkCost{}
	report.TotalNetworkCost = 0

	report.Namespaces = aggregateByNamespace(allPods)
	addStorageCostToNamespaces(report.Namespaces, pvCosts)

	report.TotalMonthlyCost = report.MonthlyCost + report.TotalPVCost + report.TotalLBCost + report.TotalNetworkCost

	hasCloud := false
	for _, n := range info.Nodes {
		if n.CloudProvider != collector.CloudUnknown {
			hasCloud = true
			break
		}
	}

	if len(info.Workloads) > 0 && hasCloud {
		assignWorkloadCosts(info.Workloads, allPods, report.Namespaces)
		// An incomplete ReplicaSet index can leave a Deployment's pod set
		// short with nothing to show for it, so its cost is no better than
		// the residual estimate.
		ownersResolved := info.Discovery.ReplicaSets.Established()
		if !ownersResolved {
			for i := range info.Workloads {
				if info.Workloads[i].Kind == "Deployment" {
					info.Workloads[i].CostEstimated = true
				}
			}
		}
		report.SpotReadiness = CheckSpotReadiness(info.Workloads, info.Discovery.PDBs)

		// assumes homogeneous cluster for spot discount lookup
		var spotDiscount float64
		if len(info.Nodes) > 0 {
			sd := a.pricing.GetSpotDiscount(ctx, info.Nodes[0].InstanceType, info.Nodes[0].Region)
			spotDiscount = sd.Discount
			for i := range report.SpotReadiness {
				if report.SpotReadiness[i].Status == "spot-ready" {
					report.SpotReadiness[i].Discount = sd.Discount
					report.SpotReadiness[i].InterruptionRate = sd.InterruptionRate
					report.SpotReadiness[i].PricingSource = sd.Source
				}
			}
		}
		report.SpotSavings = SpotSavings(report.SpotReadiness)
		// The residual splits by replica count, so an ineligible workload's
		// cost lands on eligible ones and overstates the opportunity. Only
		// established costs may back the aggregate.
		if !ownersResolved {
			established := make([]SpotReadiness, 0, len(report.SpotReadiness))
			for _, s := range report.SpotReadiness {
				if !s.CostEstimated {
					established = append(established, s)
				}
			}
			report.SpotSavings = SpotSavings(established)
			report.SpotSavingsPartial = true
		}
		// Mark savings as partial when disruption tolerance is unknown.
		for _, s := range report.SpotReadiness {
			if s.Status == "undetermined" {
				report.SpotSavingsPartial = true
				break
			}
		}

		// apply real spot discount to waste analysis
		if report.WasteAnalysis != nil && report.WasteAnalysis.PotentialSavings > 0 {
			for _, s := range report.SpotReadiness {
				d := s.Discount
				// Preserve the legacy waste estimate when PDB discovery fails.
				if s.Status == "undetermined" {
					d = spotDiscount
				} else if s.Status != "spot-ready" {
					continue
				}
				if d > 0 {
					report.WasteAnalysis.PotentialSavings *= d
					break
				}
			}
		}
	}

	if hasPrometheus && len(allPods) > 0 {
		var validPods []PodEfficiency
		for _, p := range allPods {
			if p.CPUEfficiency >= 0 {
				validPods = append(validPods, p)
			}
		}
		sorted := make([]PodEfficiency, len(validPods))
		copy(sorted, validPods)
		sort.Slice(sorted, func(i, j int) bool {
			return sorted[i].CPUEfficiency < sorted[j].CPUEfficiency
		})
		if len(sorted) > maxPodEfficiency {
			sorted = sorted[:maxPodEfficiency]
		}
		report.InefficientPods = sorted
	}

	return report, nil
}

func hasPrometheusMetrics(nodes []collector.NodeInfo) bool {
	for _, node := range nodes {
		if node.CPUUsage > 0 || node.MemoryUsage > 0 {
			return true
		}
	}
	return false
}

func (a *Analyzer) calculateNodeCost(ctx context.Context, node collector.NodeInfo, hasPrometheus, idleEstablished bool) (NodeCost, []PodEfficiency, error) {
	if node.CPUAllocatable <= 0 || node.MemAllocatable <= 0 {
		return NodeCost{Name: node.Name, InstanceType: node.InstanceType}, nil, nil
	}

	np, err := a.pricing.GetNodePricing(ctx, node)
	if err != nil {
		return NodeCost{}, nil, err
	}
	if np == nil {
		return NodeCost{Name: node.Name, InstanceType: node.InstanceType}, nil, nil
	}

	podEfficiencies := calculatePodEfficiencies(node.Pods, np, hasPrometheus)

	var totalPodCPUHourly, totalPodRAMHourly float64
	for _, p := range podEfficiencies {
		totalPodCPUHourly += p.CPUCost / hoursPerMonth
		totalPodRAMHourly += p.RAMCost / hoursPerMonth
	}

	cpuCores := float64(node.CPUAllocatable) / 1000.0
	ramGiB := float64(node.MemAllocatable) / (1024 * 1024 * 1024)
	nodeCPUCostHourly := np.CPUCostPerCore * cpuCores
	nodeRAMCostHourly := np.RAMCostPerGiB * ramGiB

	cpuIdleHourly := math.Max(0, nodeCPUCostHourly-totalPodCPUHourly)
	ramIdleHourly := math.Max(0, nodeRAMCostHourly-totalPodRAMHourly)
	idleCostHourly := cpuIdleHourly + ramIdleHourly

	idlePercent := 0.0
	if np.HourlyTotal > 0 {
		idlePercent = idleCostHourly / np.HourlyTotal
	}

	nc := NodeCost{
		Name:           node.Name,
		InstanceType:   node.InstanceType,
		Region:         node.Region,
		IsSpot:         node.IsSpot,
		HourlyPrice:    np.HourlyTotal,
		MonthlyPrice:   np.HourlyTotal * hoursPerMonth,
		PodCount:       len(node.Pods),
		CPUCostPerCore: np.CPUCostPerCore,
		RAMCostPerGiB:  np.RAMCostPerGiB,
		GPUCostPerUnit: np.GPUCostPerUnit,
		GPUCount:       node.GPUCount,
	}
	if !idleEstablished {
		return nc, podEfficiencies, nil
	}

	cpuRequested := resourcePercentage(sumPodCPU(node.Pods), node.CPUAllocatable)
	memRequested := resourcePercentage(sumPodMemory(node.Pods), node.MemAllocatable)
	idleCostMonthly := idleCostHourly * hoursPerMonth
	nc.CPURequested = &cpuRequested
	nc.MemRequested = &memRequested
	nc.IdleCostHourly = &idleCostHourly
	nc.IdleCostMonthly = &idleCostMonthly
	nc.IdlePercent = &idlePercent
	nc.CPUIdleCost = cpuIdleHourly * hoursPerMonth
	nc.RAMIdleCost = ramIdleHourly * hoursPerMonth
	return nc, podEfficiencies, nil
}

func calculatePodEfficiencies(pods []collector.PodInfo, np *pricing.NodePricing, hasPrometheus bool) []PodEfficiency {
	var result []PodEfficiency

	for _, pod := range pods {
		if pod.CPURequest == 0 && pod.MemoryRequest == 0 {
			continue
		}

		cpuEff := -1.0
		if pod.CPURequest > 0 {
			cpuEff = pod.CPUUsage / (float64(pod.CPURequest) / 1000.0)
		}

		memEff := -1.0
		if pod.MemoryRequest > 0 {
			memEff = float64(pod.MemoryUsage) / float64(pod.MemoryRequest)
		}

		cpuCores := float64(pod.CPURequest) / 1000.0
		if hasPrometheus && pod.CPUUsage > cpuCores {
			cpuCores = pod.CPUUsage
		}

		ramGiB := float64(pod.MemoryRequest) / (1024 * 1024 * 1024)
		usageGiB := float64(pod.MemoryUsage) / (1024 * 1024 * 1024)
		if hasPrometheus && usageGiB > ramGiB {
			ramGiB = usageGiB
		}

		cpuHourlyCost := cpuCores * np.CPUCostPerCore
		ramHourlyCost := ramGiB * np.RAMCostPerGiB
		gpuHourlyCost := float64(pod.GPURequest) * np.GPUCostPerUnit
		podHourlyCost := cpuHourlyCost + ramHourlyCost + gpuHourlyCost

		result = append(result, PodEfficiency{
			Name:            pod.Name,
			Namespace:       pod.Namespace,
			OwnerKind:       pod.OwnerKind,
			OwnerName:       pod.OwnerName,
			CPURequest:      pod.CPURequest,
			CPUUsage:        pod.CPUUsage,
			CPUEfficiency:   cpuEff,
			MemRequest:      pod.MemoryRequest,
			MemUsage:        pod.MemoryUsage,
			MemEfficiency:   memEff,
			MonthlyCost:     podHourlyCost * hoursPerMonth,
			CPUCost:         cpuHourlyCost * hoursPerMonth,
			RAMCost:         ramHourlyCost * hoursPerMonth,
			GPUCost:         gpuHourlyCost * hoursPerMonth,
			GPURequest:      pod.GPURequest,
			CPUP95Usage:     pod.CPUP95Usage,
			MemoryP95Usage:  pod.MemoryP95Usage,
			CPUP95Available: pod.CPUP95Available,
			MemP95Available: pod.MemP95Available,
		})
	}

	return result
}

func aggregateByNamespace(pods []PodEfficiency) []NamespaceCost {
	nsMap := make(map[string]*NamespaceCost)
	for _, p := range pods {
		ns, ok := nsMap[p.Namespace]
		if !ok {
			ns = &NamespaceCost{Name: p.Namespace}
			nsMap[p.Namespace] = ns
		}
		ns.PodCount++
		ns.CPURequest += p.CPURequest
		ns.CPUUsage += p.CPUUsage
		ns.MemRequest += p.MemRequest
		ns.MemUsage += p.MemUsage
		ns.MonthlyCost += p.MonthlyCost
		ns.CPUCost += p.CPUCost
		ns.RAMCost += p.RAMCost
	}

	result := make([]NamespaceCost, 0, len(nsMap))
	for _, ns := range nsMap {
		result = append(result, *ns)
	}

	sort.Slice(result, func(i, j int) bool {
		return result[i].MonthlyCost > result[j].MonthlyCost
	})
	return result
}

func sumPodCPU(pods []collector.PodInfo) int64 {
	var total int64
	for _, p := range pods {
		total += p.CPURequest
	}
	return total
}

func sumPodMemory(pods []collector.PodInfo) int64 {
	var total int64
	for _, p := range pods {
		total += p.MemoryRequest
	}
	return total
}

func resourcePercentage(used, total int64) float64 {
	if total == 0 {
		return 0
	}
	return float64(used) / float64(total)
}

func recommendationFor(nc NodeCost, idlePercent float64) string {
	if nc.PodCount == 0 {
		return "Node has no pods - consider removing or cordoning"
	}
	if idlePercent > 0.9 {
		return "Very high idle (>90%) - consider smaller instance type"
	}
	if !nc.IsSpot && idlePercent > 0.7 {
		return "High idle on on-demand - consider spot instances"
	}
	return "Review workload placement"
}

func calculatePVCosts(ctx context.Context, pvcs []collector.PVCInfo, p pricing.Provider) []PVCost {
	var result []PVCost
	for _, pvc := range pvcs {
		gib := float64(pvc.RequestedBytes) / (1024 * 1024 * 1024)
		if gib <= 0 {
			continue
		}
		pricePerMonth := p.GetStoragePricePerGiBMonth(ctx, pvc.StorageClass)
		result = append(result, PVCost{
			Name:         pvc.Name,
			Namespace:    pvc.Namespace,
			StorageClass: pvc.StorageClass,
			CapacityGiB:  gib,
			MonthlyCost:  gib * pricePerMonth,
		})
	}
	return result
}

func calculateLBCosts(lbs []collector.LBServiceInfo, p pricing.Provider) []LBCost {
	var result []LBCost
	pricePerHour := p.GetLoadBalancerPricePerHour()
	for _, lb := range lbs {
		result = append(result, LBCost{
			Name:        lb.Name,
			Namespace:   lb.Namespace,
			MonthlyCost: pricePerHour * hoursPerMonth,
		})
	}
	return result
}

func addStorageCostToNamespaces(namespaces []NamespaceCost, pvCosts []PVCost) {
	nsMap := make(map[string]int)
	for i, ns := range namespaces {
		nsMap[ns.Name] = i
	}
	for _, pv := range pvCosts {
		if idx, ok := nsMap[pv.Namespace]; ok {
			namespaces[idx].StorageCost += pv.MonthlyCost
			namespaces[idx].MonthlyCost += pv.MonthlyCost
		}
	}
}

func workloadKey(namespace, kind, name string) string {
	return namespace + "/" + kind + "/" + name
}

// assignWorkloadCosts attributes per-pod costs to workloads by ownership.
// Unresolved workloads receive the namespace residual proportional to replicas.
func assignWorkloadCosts(workloads []collector.WorkloadInfo, pods []PodEfficiency, namespaces []NamespaceCost) {
	podCostByOwner := make(map[string]float64)
	for _, p := range pods {
		if p.OwnerKind == "" {
			continue
		}
		key := workloadKey(p.Namespace, p.OwnerKind, p.OwnerName)
		podCostByOwner[key] += p.MonthlyCost
	}

	// Namespace compute costs (excluding storage)
	nsComputeCost := make(map[string]float64)
	for _, ns := range namespaces {
		nsComputeCost[ns.Name] = ns.MonthlyCost - ns.StorageCost
	}

	// First pass: assign resolved workloads, track resolved totals per namespace
	nsResolvedTotal := make(map[string]float64)
	type unresolvedEntry struct {
		index    int
		replicas int32
	}
	nsUnresolved := make(map[string][]unresolvedEntry)

	for i := range workloads {
		w := &workloads[i]
		key := workloadKey(w.Namespace, w.Kind, w.Name)
		if cost, ok := podCostByOwner[key]; ok {
			w.MonthlyCost = cost
			nsResolvedTotal[w.Namespace] += cost
		} else if w.Replicas == 0 {
			w.MonthlyCost = 0
		} else {
			nsUnresolved[w.Namespace] = append(nsUnresolved[w.Namespace], unresolvedEntry{i, w.Replicas})
		}
	}

	// Second pass: distribute residual to unresolved workloads
	for ns, entries := range nsUnresolved {
		residual := math.Max(0, nsComputeCost[ns]-nsResolvedTotal[ns])
		var totalReplicas int32
		for _, e := range entries {
			totalReplicas += e.replicas
			workloads[e.index].CostEstimated = true
		}
		if totalReplicas == 0 {
			continue
		}
		for _, e := range entries {
			workloads[e.index].MonthlyCost = residual * float64(e.replicas) / float64(totalReplicas)
		}
	}
}

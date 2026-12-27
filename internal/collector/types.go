package collector

import "time"

type CloudProvider string

const (
	CloudAWS     CloudProvider = "aws"
	CloudGCP     CloudProvider = "gcp"
	CloudAzure   CloudProvider = "azure"
	CloudUnknown CloudProvider = "unknown"
)

type NodeInfo struct {
	Name           string
	InternalIP     string
	InstanceType   string
	Region         string
	Zone           string
	CloudProvider  CloudProvider
	CPUCores       int64
	MemoryBytes    int64
	CPUAllocatable int64
	MemAllocatable int64
	CPUUsage       float64
	MemoryUsage    int64
	GPUCount       int64
	GPUType        string // e.g. "Tesla-T4", "A100"
	IsSpot         bool
	CreatedAt      time.Time
	ProviderID     string
	Labels         map[string]string
	Pods           []PodInfo
}

type PodInfo struct {
	Name            string
	Namespace       string
	OwnerKind       string // resolved controller: "Deployment", "StatefulSet", "DaemonSet"
	OwnerName       string
	CPURequest      int64
	CPULimit        int64
	MemoryRequest   int64
	MemoryLimit     int64
	GPURequest      int64 // nvidia.com/gpu
	CPUUsage        float64
	MemoryUsage     int64
	CPUP95Usage     float64 // p95 CPU usage in cores (over analysis period)
	MemoryP95Usage  int64   // p95 memory usage in bytes (over analysis period)
	CPUP95Available bool    // true if P95 query returned data for this pod
	MemP95Available bool    // true if P95 query returned data for this pod
}

type PVCInfo struct {
	Name           string
	Namespace      string
	StorageClass   string
	RequestedBytes int64
	VolumeName     string
	CloudDiskID    string // vol-xxx (AWS) or Azure disk resource path
}

type LBServiceInfo struct {
	Name      string
	Namespace string
	Hostname  string // ELB hostname or Azure LB IP
}

type WorkloadInfo struct {
	Name      string
	Namespace string
	Kind      string
	// UID is the object's identity: a workload deleted and recreated under the
	// same name is a different object.
	UID string
	// ResourceVersion is opaque. Kubernetes documents it as a value clients pass
	// back unmodified and must not parse or compare for ordering.
	ResourceVersion string
	// Generation is the sequence number of the desired state, which is what a
	// plan is about. A later execution compares this rather than the resource
	// version, which moves on status writes the plan is not about.
	Generation            int64
	Replicas              int32
	HasLocalStorage       bool
	HasGPU                bool
	MaxUnavailable        int32
	PDBMinAvailable       int32
	PDBMaxUnavailable     int32
	PDBFound              bool
	PDBUsesMaxUnavailable bool
	PriorityClass         string
	MonthlyCost           float64
	// CostEstimated means MonthlyCost is a namespace-residual share, or a sum
	// taken while owner resolution was incomplete and the pod set may be short.
	CostEstimated bool

	// Execution metadata: the controller as it is written down, which a later
	// change would be written against. Every value is text an author chose.
	//
	// Populated only by CollectWithExecutionMetadata; Collect leaves them zero.
	Labels      map[string]string
	Annotations map[string]string
	Containers  []ContainerSpec
}

// ContainerSpec is one container's resource block from the controller's pod
// template. It carries no environment, image, volume mounts or command;
// environment in particular is where credentials live.
type ContainerSpec struct {
	Name          string
	CPURequest    int64 // millicores
	CPULimit      int64 // millicores
	MemoryRequest int64 // bytes
	MemoryLimit   int64 // bytes

	// A request that is absent and one of zero both arrive as zero above.
	// These say which it was, per resource, so a later check can tell a
	// changed manifest from an unchanged figure.
	CPURequestSet    bool
	MemoryRequestSet bool
}

// Completeness says how much of a listing was read. Short of ReadComplete, an
// absent resource was not observed rather than shown not to exist.
type Completeness string

const (
	ReadComplete Completeness = "complete"
	ReadPartial  Completeness = "partial"
	ReadFailed   Completeness = "failed"
)

// Established reports whether absence from the listing is evidence of absence.
func (c Completeness) Established() bool { return c == ReadComplete }

// Discovery records how completely the supporting listings were read. Nodes
// and pods are absent: a failure in either fails the whole collection.
type Discovery struct {
	Services  Completeness
	Ingresses Completeness
	PDBs      Completeness
	PVCs      Completeness
	PVs       Completeness

	// ReplicaSets resolves Deployment ownership. StatefulSets and DaemonSets
	// name their controller on the pod, so only Deployments depend on it.
	ReplicaSets Completeness

	// Namespace is the scope the listings covered; empty means cluster-wide.
	Namespace string
}

// LoadBalancersEstablished reports whether every load balancer was seen.
// Service and Ingress backed ones come from different listings, so both count.
func (d Discovery) LoadBalancersEstablished() bool {
	return d.clusterWide() && d.Services.Established() && d.Ingresses.Established()
}

// clusterWide reports whether the read covered the whole cluster. A namespaced
// read cannot show a billed resource has no owner: the owner may be elsewhere.
func (d Discovery) clusterWide() bool { return d.Namespace == "" }

// IdleEstablished reports whether node idle is derivable. Idle is node capacity
// less the pods placed on it, so a namespaced read cannot establish it.
func (d Discovery) IdleEstablished() bool { return d.clusterWide() }

// DisksEstablished reports whether every disk was seen. Claims come from the
// PVC listing and the volume id they match on from the PV listing.
func (d Discovery) DisksEstablished() bool {
	return d.clusterWide() && d.PVCs.Established() && d.PVs.Established()
}

type ClusterInfo struct {
	Nodes         []NodeInfo
	TotalNodes    int
	TotalPods     int
	PVCs          []PVCInfo
	LoadBalancers []LBServiceInfo
	Workloads     []WorkloadInfo

	Discovery Discovery
}

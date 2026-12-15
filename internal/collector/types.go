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
	ResourceVersion       string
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
}

type ClusterInfo struct {
	Nodes         []NodeInfo
	TotalNodes    int
	TotalPods     int
	PVCs          []PVCInfo
	LoadBalancers []LBServiceInfo
	Workloads     []WorkloadInfo
}

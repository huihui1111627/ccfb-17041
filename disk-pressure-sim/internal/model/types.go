// Package model defines the data model for the node disk-pressure / eviction simulator.
// All sizes are in MiB; all rates are in MiB per tick (tick length is configurable).
package model

import "fmt"

// TickSeconds is the simulated time represented by one tick.
const TickSeconds = 10

// QoS classes, derived the same way Kubernetes derives QoS for ephemeral storage:
// a pod with request==limit on the resource is Guaranteed-equivalent here, a pod
// with only a request is Burstable, a pod with neither is BestEffort.
type QoS string

const (
	QoSGuaranteed QoS = "Guaranteed"
	QoSBurstable  QoS = "Burstable"
	QoSBestEffort QoS = "BestEffort"
)

// Profile describes one container image's write behavior and storage config.
type Profile struct {
	Name string `json:"name"`
	Kind string `json:"kind"` // core / service / log-heavy / tmp-writer / readonly / batch

	// Write-layer behavior.
	WritableRate float64 `json:"writableRate"` // steady MiB/tick into the writable layer
	LogRate      float64 `json:"logRate"`      // stdout log MiB/tick before rotation
	TempRate     float64 `json:"tempRate"`     // temp-file MiB/tick
	TempMax      float64 `json:"tempMax"`      // temp dir max size; files are deleted past this (cleanup cycle)
	LogMaxFile   float64 `json:"logMaxFile"`   // size at which the active log rotates
	LogMaxFiles  int     `json:"logMaxFiles"`  // retained rotated logs; older ones are deleted
	UseTmpfs     bool    `json:"useTmpfs"`     // temp dir mounted as tmpfs (RAM, not node disk)
	RestartEvery int     `json:"restartEvery"` // >0: batch/cron profile, container restarts each N ticks

	// Declared ephemeral storage. Zero means unset (no request / no limit).
	StorageRequestMiB float64 `json:"storageRequestMiB"`
	StorageLimitMiB   float64 `json:"storageLimitMiB"`

	// Scheduling weight: lower PriorityClass value means lower-priority, evicted first.
	Priority int `json:"priority"`

	ImageMiB float64 `json:"imageMiB"` // image footprint on a node (shared by all pods of the image)
}

// QoSClass derives the storage QoS class from the declared request/limit.
func (p Profile) QoSClass() QoS {
	switch {
	case p.StorageRequestMiB > 0 && p.StorageLimitMiB > 0 && p.StorageRequestMiB == p.StorageLimitMiB:
		return QoSGuaranteed
	case p.StorageRequestMiB > 0 || p.StorageLimitMiB > 0:
		return QoSBurstable
	default:
		return QoSBestEffort
	}
}

// DeploymentSpec asks the simulator to place Replicas pods of a profile.
type DeploymentSpec struct {
	ProfileName string `json:"profileName"`
	Replicas    int    `json:"replicas"`
}

// Scenario is one full simulation configuration.
type Scenario struct {
	Name        string  `json:"name"`
	Description string  `json:"description"`
	Seed        int64   `json:"seed"`
	Ticks       int     `json:"ticks"`
	NodeCount   int     `json:"nodeCount"`
	NodeCapMiB  float64 `json:"nodeCapMiB"`

	// Kubelet-style eviction thresholds, expressed as percent of node capacity.
	SoftEvictPct float64 `json:"softEvictPct"` // e.g. 80
	HardEvictPct float64 `json:"hardEvictPct"` // e.g. 90
	SoftGraceTick int    `json:"softGraceTick"` // ticks node must stay above soft threshold before eviction

	// Reclaim attempts before eviction, in order: unused images, then exited containers.
	GCUnusedImages       bool `json:"gcUnusedImages"`
	GCExitedContainers   bool `json:"gcExitedContainers"`
	EnforcePodStorageLimit bool `json:"enforcePodStorageLimit"` // per-pod limit eviction (kubelet enforces always)

	// Global knobs for change scenarios.
	OverrideTmpfs    bool `json:"overrideTmpfs"`    // force every temp dir to tmpfs
	LogRotateScale   int  `json:"logRotateScale"`   // >1: shrink log retention; see engine
	DisableReschedule bool `json:"disableReschedule"` // stress knob: evicted pods stay Pending (no backfill)

	Deployments []DeploymentSpec `json:"deployments"`
	// Profile overrides applied on top of the base profile library (keyed by name).
	ProfileOverrides map[string]Profile `json:"profileOverrides"`
}

// PodPhase is the lifecycle state of a pod instance.
type PodPhase string

const (
	PodRunning    PodPhase = "Running"
	PodPending    PodPhase = "Pending" // evicted, waiting to be rescheduled
	PodSucceeded  PodPhase = "Succeeded"
	PodFailed     PodPhase = "Failed" // backoff limit exhausted
)

// EventKind enumerates everything recorded on the cluster event log.
type EventKind string

const (
	EvSoftPressure   EventKind = "SoftPressure"
	EvHardPressure   EventKind = "HardPressure"
	EvGCImage        EventKind = "GCImage"
	EvGCExited       EventKind = "GCExited"
	EvEvict          EventKind = "Evict"
	EvReschedule     EventKind = "Reschedule"
	EvLimitEvict     EventKind = "LimitEvict"
	EvRotate         EventKind = "LogRotate"
	EvBatchRestart   EventKind = "BatchRestart"
	EvBackoffFail    EventKind = "BackoffFail"
)

// Event is one timestamped occurrence.
type Event struct {
	Tick      int       `json:"tick"`
	Time      string    `json:"time"` // human-readable hh:mm:ss
	Kind      EventKind `json:"kind"`
	Node      string    `json:"node,omitempty"`
	Pod       string    `json:"pod,omitempty"`
	Profile   string    `json:"profile,omitempty"`
	ToNode    string    `json:"toNode,omitempty"`
	AmountMiB float64   `json:"amountMiB,omitempty"`
	Reason    string    `json:"reason,omitempty"`
}

// PodSnapshot is the full runtime state of one pod instance.
type PodSnapshot struct {
	UID             string   `json:"uid"`
	ProfileName     string   `json:"profileName"`
	Node            string   `json:"node,omitempty"`
	Phase           PodPhase `json:"phase"`
	WritableMiB     float64  `json:"writableMiB"`
	LogMiB          float64  `json:"logMiB"`
	TempMiB         float64  `json:"tempMiB"`
	ExitedMiB       float64  `json:"exitedMiB"` // dead container layer waiting for exited-container GC
	Tmpfs           bool     `json:"tmpfs"`
	PendingSince    int      `json:"pendingSince,omitempty"`
	RestartCount    int      `json:"restartCount"`
	EvictionCount   int      `json:"evictionCount"`
	AgeOnNodeTick   int      `json:"ageOnNodeTick"`
	ActiveLogMiB    float64  `json:"activeLogMiB"`
	RotatedLogs     int      `json:"rotatedLogs"`
}

// EphemeralUsage returns the pod's disk footprint that counts against node disk
// (tmpfs temp dirs are RAM and excluded).
func (s *PodSnapshot) EphemeralUsage() float64 {
	base := s.WritableMiB + s.ExitedMiB + s.LogMiB + s.ActiveLogMiB
	if s.Tmpfs {
		return base // tmpfs temp dir is RAM, excluded from node disk
	}
	return base + s.TempMiB
}

// NodeSnapshot is the runtime state of one node.
type NodeSnapshot struct {
	Name        string   `json:"name"`
	CapacityMiB float64  `json:"capacityMiB"`
	ImagesMiB   float64  `json:"imagesMiB"` // shared image store
	ImageList   []string `json:"imageList"`
	Pods        []string `json:"pods"` // pod UIDs on this node (running + exited)
	SoftSince   int      `json:"softSince"` // tick at which soft pressure began, -1 if none
}

// UsageMiB computes total disk used: images + every present pod's ephemeral storage.
func (n *NodeSnapshot) UsageMiB(pods map[string]*PodSnapshot) float64 {
	total := n.ImagesMiB
	for _, uid := range n.Pods {
		if p, ok := pods[uid]; ok {
			total += p.EphemeralUsage()
		}
	}
	return total
}

// NodeSample is one stacked-area chart sample for one node.
type NodeSample struct {
	Tick      int     `json:"tick"`
	Time      string  `json:"time"`
	Images    float64 `json:"images"`
	Writable  float64 `json:"writable"`
	Logs      float64 `json:"logs"`
	Temp      float64 `json:"temp"` // disk-backed temp only
	Total     float64 `json:"total"`
	SoftLine  float64 `json:"softLine"`
	HardLine  float64 `json:"hardLine"`
}

// ScenarioResult is everything persisted per scenario run.
type ScenarioResult struct {
	Scenario      Scenario       `json:"scenario"`
	Events        []Event        `json:"events"`
	NodeSamples   map[string][]NodeSample `json:"nodeSamples"`
	FinalNodes    []NodeSnapshot `json:"finalNodes"`
	FinalPods     []PodSnapshot  `json:"finalPods"`
	Stats         ScenarioStats  `json:"stats"`
	Recommendations []Recommendation `json:"recommendations,omitempty"`
}

// ScenarioStats aggregates the headline numbers used in comparisons.
type ScenarioStats struct {
	TotalEvictions       int            `json:"totalEvictions"`
	LimitEvictions       int            `json:"limitEvictions"`
	CoreEvictions        int            `json:"coreEvictions"`
	EvictionsByProfile   map[string]int `json:"evictionsByProfile"`
	NodesHitSoft         int            `json:"nodesHitSoft"`
	NodesHitHard         int            `json:"nodesHitHard"`
	GCReclaimedMiB       float64        `json:"gcReclaimedMiB"`
	MaxClusterUsedPct    float64        `json:"maxClusterUsedPct"`
	StableTick           int            `json:"stabilizeTick"` // first tick after which no more evictions occur
	FirstPressureTick    int            `json:"firstPressureTick"`
	Reschedules          int            `json:"reschedules"`
}

// Recommendation is a storage request/limit suggestion for one profile.
type Recommendation struct {
	ProfileName        string  `json:"profileName"`
	CurrentRequestMiB  float64 `json:"currentRequestMiB"`
	CurrentLimitMiB    float64 `json:"currentLimitMiB"`
	SuggestedRequestMiB float64 `json:"suggestedRequestMiB"`
	SuggestedLimitMiB  float64 `json:"suggestedLimitMiB"`
	Reason             string  `json:"reason"`
}

// PredictedEvent is one event produced by the independent analytical predictor.
type PredictedEvent struct {
	Tick    int    `json:"tick"`
	Node    string `json:"node"`
	Kind    string `json:"kind"`
	Pod     string `json:"pod,omitempty"`
	Profile string `json:"profile,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// PredictionComparison is the output of predictor vs. actual simulation.
type PredictionComparison struct {
	ScenarioName string         `json:"scenarioName"`
	Matched      []MatchedEvent `json:"matched"`
	OnlyActual   []Event        `json:"onlyActual"`
	OnlyPredicted []PredictedEvent `json:"onlyPredicted"`
	MatchRate    float64        `json:"matchRate"`
	// VictimIdentityRate ignores timing and compares only the (node, pod) set of
	// eviction victims — the key correctness target for "who gets evicted first".
	VictimIdentityRate float64 `json:"victimIdentityRate"`
	ActualVictimCount  int     `json:"actualVictimCount"`
	PredictedVictimCount int   `json:"predictedVictimCount"`
	SharedVictimCount  int     `json:"sharedVictimCount"`
}

// MatchedEvent pairs a predicted eviction with the actual one.
type MatchedEvent struct {
	PredTick int    `json:"predTick"`
	ActTick  int    `json:"actTick"`
	TickDiff int    `json:"tickDiff"`
	Node     string `json:"node"`
	Pod      string `json:"pod"`
	Profile  string `json:"profile"`
	Kind     string `json:"kind"`
}

// FormatTick renders a tick index as hh:mm:ss of simulated time.
func FormatTick(tick int) string {
	sec := tick * TickSeconds
	h := sec / 3600
	m := (sec % 3600) / 60
	s := sec % 60
	return fmt.Sprintf("%02d:%02d:%02d", h, m, s)
}

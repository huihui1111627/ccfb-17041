// Package sim: container profile library and cluster construction.
package sim

import "disksim/internal/model"

// BaseProfiles returns the 24 container images the cluster runs.
// Rates are MiB per 10s tick. The library deliberately covers every behavior
// named in the incident: log-heavy, temp-file writers, read-only, a disk runaway,
// and each storage-QoS class (Guaranteed / Burstable / BestEffort).
func BaseProfiles() map[string]model.Profile {
	const (
		defaultLogFile = 200.0
		defaultLogKeep = 5
	)
	return map[string]model.Profile{
		// ---- Core trading services (protected tier) ----
		// These keep Guaranteed/Burstable storage QoS but carry a real, non-trivial
		// footprint (local WAL/data + retained logs) so that under an extreme storm —
		// after every BestEffort/Burstable neighbor is swept — they can still hold a
		// node above threshold and be the final eviction, exactly as in the incident.
		"core-payment": {Name: "core-payment", Kind: "core", WritableRate: 0.5, LogRate: 0.4, TempRate: 0.01, TempMax: 300,
			LogMaxFile: defaultLogFile, LogMaxFiles: defaultLogKeep, UseTmpfs: true,
			StorageRequestMiB: 3000, StorageLimitMiB: 3000, Priority: 1000, ImageMiB: 450},
		"core-ledger": {Name: "core-ledger", Kind: "core", WritableRate: 0.4, LogRate: 0.3, TempRate: 0.01, TempMax: 300,
			LogMaxFile: defaultLogFile, LogMaxFiles: defaultLogKeep, UseTmpfs: true,
			StorageRequestMiB: 3000, StorageLimitMiB: 3000, Priority: 1000, ImageMiB: 420},
		"core-gateway": {Name: "core-gateway", Kind: "core", WritableRate: 0.35, LogRate: 0.6,
			LogMaxFile: defaultLogFile, LogMaxFiles: defaultLogKeep,
			StorageRequestMiB: 2000, StorageLimitMiB: 4000, Priority: 900, ImageMiB: 280},
		"core-auth": {Name: "core-auth", Kind: "core", WritableRate: 0.3, LogRate: 0.3,
			LogMaxFile: defaultLogFile, LogMaxFiles: defaultLogKeep,
			StorageRequestMiB: 2500, StorageLimitMiB: 2500, Priority: 950, ImageMiB: 220},
		"core-risk": {Name: "core-risk", Kind: "core", WritableRate: 0.35, LogRate: 0.4, TempRate: 0.01, TempMax: 250,
			LogMaxFile: defaultLogFile, LogMaxFiles: defaultLogKeep, UseTmpfs: true,
			StorageRequestMiB: 2800, StorageLimitMiB: 2800, Priority: 980, ImageMiB: 300},

		// ---- Ordinary services ----
		"svc-order": {Name: "svc-order", Kind: "service", WritableRate: 0.04, LogRate: 0.15, TempRate: 0.03, TempMax: 500,
			LogMaxFile: defaultLogFile, LogMaxFiles: defaultLogKeep,
			StorageRequestMiB: 1500, StorageLimitMiB: 3000, Priority: 500, ImageMiB: 350},
		"svc-inventory": {Name: "svc-inventory", Kind: "service", WritableRate: 0.03, LogRate: 0.08, TempRate: 0.05, TempMax: 400,
			LogMaxFile: defaultLogFile, LogMaxFiles: defaultLogKeep,
			StorageRequestMiB: 1000, StorageLimitMiB: 0, Priority: 400, ImageMiB: 300},
		"svc-pricing": {Name: "svc-pricing", Kind: "service", WritableRate: 0.02, LogRate: 0.05,
			LogMaxFile: defaultLogFile, LogMaxFiles: defaultLogKeep,
			Priority: 300, ImageMiB: 240}, // BestEffort: no request, no limit
		"svc-notify": {Name: "svc-notify", Kind: "service", WritableRate: 0.01, LogRate: 0.04,
			LogMaxFile: defaultLogFile, LogMaxFiles: defaultLogKeep,
			Priority: 200, ImageMiB: 180}, // BestEffort
		"svc-search": {Name: "svc-search", Kind: "service", WritableRate: 0.05, LogRate: 0.10, TempRate: 0.02, TempMax: 300,
			LogMaxFile: defaultLogFile, LogMaxFiles: defaultLogKeep,
			StorageRequestMiB: 1200, StorageLimitMiB: 2500, Priority: 450, ImageMiB: 400},

		// ---- Log-heavy containers (rotation is their only defense) ----
		"log-heavy-nginx": {Name: "log-heavy-nginx", Kind: "log-heavy", WritableRate: 0.01, LogRate: 0.40,
			LogMaxFile: 100, LogMaxFiles: 3, Priority: 150, ImageMiB: 200}, // BestEffort
		"log-heavy-app": {Name: "log-heavy-app", Kind: "log-heavy", WritableRate: 0.02, LogRate: 0.55,
			LogMaxFile: 100, LogMaxFiles: 3, Priority: 100, ImageMiB: 320}, // BestEffort, lowest priority
		"log-gateway": {Name: "log-gateway", Kind: "log-heavy", WritableRate: 0.01, LogRate: 0.35,
			LogMaxFile: 100, LogMaxFiles: 4, StorageRequestMiB: 800, Priority: 250, ImageMiB: 260},

		// ---- Temp-file writers ----
		"tmp-etl": {Name: "tmp-etl", Kind: "tmp-writer", WritableRate: 0.01, LogRate: 0.03, TempRate: 1.2, TempMax: 1500,
			LogMaxFile: defaultLogFile, LogMaxFiles: defaultLogKeep, Priority: 120, ImageMiB: 380}, // BestEffort
		"tmp-report": {Name: "tmp-report", Kind: "tmp-writer", WritableRate: 0.005, LogRate: 0.02, TempRate: 0.8, TempMax: 800,
			LogMaxFile: defaultLogFile, LogMaxFiles: defaultLogKeep, Priority: 110, ImageMiB: 300}, // BestEffort
		"tmp-video": {Name: "tmp-video", Kind: "tmp-writer", WritableRate: 0.01, LogRate: 0.02, TempRate: 2.0, TempMax: 2000,
			LogMaxFile: defaultLogFile, LogMaxFiles: defaultLogKeep, Priority: 130, ImageMiB: 420}, // BestEffort
		"tmp-convert": {Name: "tmp-convert", Kind: "tmp-writer", WritableRate: 0.01, LogRate: 0.02, TempRate: 1.0, TempMax: 600,
			LogMaxFile: defaultLogFile, LogMaxFiles: defaultLogKeep,
			StorageRequestMiB: 500, Priority: 140, ImageMiB: 260}, // Burstable, request only

		// ---- Read-only containers: almost no disk growth ----
		"readonly-cache": {Name: "readonly-cache", Kind: "readonly", LogRate: 0.005,
			LogMaxFile: defaultLogFile, LogMaxFiles: defaultLogKeep, Priority: 350, ImageMiB: 1500}, // BestEffort, fat image
		"readonly-cdn": {Name: "readonly-cdn", Kind: "readonly", LogRate: 0.002,
			LogMaxFile: defaultLogFile, LogMaxFiles: defaultLogKeep,
			StorageRequestMiB: 300, Priority: 360, ImageMiB: 1200},
		"readonly-config": {Name: "readonly-config", Kind: "readonly",
			LogMaxFile: defaultLogFile, LogMaxFiles: defaultLogKeep,
			StorageRequestMiB: 500, StorageLimitMiB: 500, Priority: 600, ImageMiB: 80},

		// ---- Batch / cron jobs ----
		// batch-nightly is THE runaway: 14 MiB/tick into the writable layer
		// (840 MiB/min), no storage request, no limit, BestEffort. Its priority is
		// deliberately in the MIDDLE of the BestEffort pool, so several lower-priority
		// neighbors are evicted before it — reproducing the incident. Restarts every 2h.
		// The rate is tuned so one eviction does not by itself drain a node: sustained
		// pressure can sweep through the whole BestEffort/Burstable pool into Guaranteed.
		"batch-nightly": {Name: "batch-nightly", Kind: "batch", WritableRate: 22.0, LogRate: 0.30, TempRate: 1.0, TempMax: 4000,
			LogMaxFile: defaultLogFile, LogMaxFiles: defaultLogKeep, RestartEvery: 720,
			Priority: 200, ImageMiB: 500},
		"batch-ml": {Name: "batch-ml", Kind: "batch", WritableRate: 2.0, LogRate: 0.05, TempRate: 2.5, TempMax: 3000,
			LogMaxFile: defaultLogFile, LogMaxFiles: defaultLogKeep, RestartEvery: 1080,
			Priority: 90, ImageMiB: 700},
		"batch-backup": {Name: "batch-backup", Kind: "batch", WritableRate: 0.2, LogRate: 0.05, TempRate: 2.0, TempMax: 5000,
			LogMaxFile: defaultLogFile, LogMaxFiles: defaultLogKeep, RestartEvery: 900,
			StorageRequestMiB: 2000, StorageLimitMiB: 6000, Priority: 80, ImageMiB: 350},
		"batch-report-daily": {Name: "batch-report-daily", Kind: "batch", WritableRate: 0.4, LogRate: 0.10, TempRate: 1.2, TempMax: 2000,
			LogMaxFile: defaultLogFile, LogMaxFiles: defaultLogKeep, RestartEvery: 1440,
			Priority: 70, ImageMiB: 280},
	}
}

// BaseDeployments returns the replica counts used by every scenario unless overridden.
// 63 pods spread across the node pool (~5 per node at 12 nodes).
func BaseDeployments() []model.DeploymentSpec {
	return []model.DeploymentSpec{
		{ProfileName: "core-payment", Replicas: 3},
		{ProfileName: "core-ledger", Replicas: 3},
		{ProfileName: "core-gateway", Replicas: 4},
		{ProfileName: "core-auth", Replicas: 3},
		{ProfileName: "core-risk", Replicas: 3},
		{ProfileName: "svc-order", Replicas: 4},
		{ProfileName: "svc-inventory", Replicas: 3},
		{ProfileName: "svc-pricing", Replicas: 3},
		{ProfileName: "svc-notify", Replicas: 3},
		{ProfileName: "svc-search", Replicas: 3},
		{ProfileName: "log-heavy-nginx", Replicas: 4},
		{ProfileName: "log-heavy-app", Replicas: 3},
		{ProfileName: "log-gateway", Replicas: 2},
		{ProfileName: "tmp-etl", Replicas: 2},
		{ProfileName: "tmp-report", Replicas: 2},
		{ProfileName: "tmp-video", Replicas: 2},
		{ProfileName: "tmp-convert", Replicas: 2},
		{ProfileName: "readonly-cache", Replicas: 3},
		{ProfileName: "readonly-cdn", Replicas: 2},
		{ProfileName: "readonly-config", Replicas: 2},
		{ProfileName: "batch-nightly", Replicas: 1},
		{ProfileName: "batch-ml", Replicas: 3},
		{ProfileName: "batch-backup", Replicas: 2},
		{ProfileName: "batch-report-daily", Replicas: 2},
	}
}

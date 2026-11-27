package sim

import (
	"fmt"
	"math"

	"disksim/internal/model"
)

// RecommendStorage derives the storage request/limit each profile should declare
// so that the eviction ranking reflects real disk behavior instead of QoS default.
//
// Inputs are the profile library and the baseline run's final pod states, from
// which the observed steady-state footprint (max across replicas) is taken.
func RecommendStorage(prof map[string]model.Profile, pods []model.PodSnapshot) []model.Recommendation {
	peak := map[string]float64{}
	for _, p := range pods {
		u := p.EphemeralUsage()
		if u > peak[p.ProfileName] {
			peak[p.ProfileName] = u
		}
	}
	names := make([]string, 0, len(prof))
	for n := range prof {
		names = append(names, n)
	}
	// Stable output order.
	for i := 0; i < len(names); i++ {
		for j := i + 1; j < len(names); j++ {
			if names[j] < names[i] {
				names[i], names[j] = names[j], names[i]
			}
		}
	}
	var recs []model.Recommendation
	for _, name := range names {
		pr := prof[name]
		observed := peak[name]

		// Analytical steady-state components (what a correctly behaving pod should need).
		logCap := float64(pr.LogMaxFiles) * pr.LogMaxFile
		tempCap := pr.TempMax
		if pr.UseTmpfs {
			tempCap = 0 // tmpfs does not consume node disk
		}
		// Writable layer of a well-behaved container: small constant working set.
		workingSet := math.Max(50, pr.WritableRate*60) // ~10 min of growth as working set
		steady := workingSet + logCap + tempCap
		// Never recommend below what was actually observed on healthy replicas.
		steady = math.Max(steady, observed)

		var request, limit float64
		var reason string
		switch pr.Kind {
		case "batch":
			// Runaway guard: limit just above the legitimate batch cycle footprint,
			// so the pod is killed by its OWN limit instead of by node pressure
			// after harming neighbors. A full cycle writes rate * cycle length.
			cycleWrites := pr.WritableRate*float64(pr.RestartEvery) +
				pr.TempRate*float64(pr.RestartEvery)
			legitCycle := math.Min(cycleWrites, tempCap+workingSet+logCap)
			request = round100(legitCycle * 1.1)
			limit = round100(legitCycle * 1.25)
			reason = fmt.Sprintf(
				"batch writes %.0f MiB/cycle; limit set to %.0f MiB (1.25x legit cycle %.0f MiB) so a runaway trips its own limit before node pressure",
				cycleWrites, limit, legitCycle)
		case "readonly":
			request = round100(math.Max(steady, 300) * 1.15)
			limit = round100(request * 1.5)
			reason = "read-only pod needs only log headroom; a small request moves it out of BestEffort so it is never a default eviction target"
		default:
			request = round100(steady * 1.25)
			limit = round100(steady * 2.0)
			reason = fmt.Sprintf(
				"steady footprint %.0f MiB (logs %.0f + temp %.0f + working set %.0f); request=1.25x, limit=2x headroom",
				steady, logCap, tempCap, workingSet)
		}
		// Core services get equal request/limit (Guaranteed storage QoS).
		if pr.Kind == "core" {
			request = round100(math.Max(request, steady*1.25))
			limit = request
			reason += "; request=limit makes storage QoS Guaranteed"
		}
		recs = append(recs, model.Recommendation{
			ProfileName:         name,
			CurrentRequestMiB:   pr.StorageRequestMiB,
			CurrentLimitMiB:     pr.StorageLimitMiB,
			SuggestedRequestMiB: request,
			SuggestedLimitMiB:   limit,
			Reason:              reason,
		})
	}
	return recs
}

// ApplyRecommendations returns a profile override map carrying the suggested values.
func ApplyRecommendations(prof map[string]model.Profile, recs []model.Recommendation) map[string]model.Profile {
	ov := map[string]model.Profile{}
	for _, r := range recs {
		p := prof[r.ProfileName]
		p.StorageRequestMiB = r.SuggestedRequestMiB
		p.StorageLimitMiB = r.SuggestedLimitMiB
		ov[r.ProfileName] = p
	}
	return ov
}

func round100(v float64) float64 {
	return math.Round(v/100) * 100
}

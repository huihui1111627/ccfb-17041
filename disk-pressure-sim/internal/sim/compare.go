package sim

import "disksim/internal/model"

// ComparePredictions diffs predicted events against the actual simulation log.
//
// Matched event classes:
//   - evictions (Evict / LimitEvict), keyed on (node, pod)
//   - pressure markers (SoftPressure / HardPressure), keyed on (node, kind)
//   - GC reclaims (GCImage keyed on (node, image); GCExited keyed on (node, kind))
//
// Reschedule events are intentionally excluded from the rate: their exact target
// node depends on continuous free-space ordering that the closed-form predictor
// approximates, so they are reported separately rather than counted as misses.
// Matching window is ±3 ticks (±30 seconds).
func ComparePredictions(scName string, pred []model.PredictedEvent, actual []model.Event) model.PredictionComparison {
	const window = 3
	res := model.PredictionComparison{ScenarioName: scName}

	type act struct {
		idx  int
		ev   model.Event
		keyA string // node
		keyB string // pod / image / kind
		kind string
		tick int
	}
	var acts []act
	for i, ev := range actual {
		switch ev.Kind {
		case model.EvEvict, model.EvLimitEvict:
			acts = append(acts, act{i, ev, ev.Node, ev.Pod, string(ev.Kind), ev.Tick})
		case model.EvSoftPressure, model.EvHardPressure:
			acts = append(acts, act{i, ev, ev.Node, string(ev.Kind), string(ev.Kind), ev.Tick})
		case model.EvGCImage:
			acts = append(acts, act{i, ev, ev.Node, ev.Profile, string(ev.Kind), ev.Tick})
		case model.EvGCExited:
			acts = append(acts, act{i, ev, ev.Node, string(ev.Kind), string(ev.Kind), ev.Tick})
		}
	}
	used := map[int]bool{}

	tryMatch := func(pe model.PredictedEvent) bool {
		bestIdx, bestDiff := -1, window+1
		for i, a := range acts {
			if used[i] || a.kind != pe.Kind || a.keyA != pe.Node {
				continue
			}
			want := pe.Pod
			if pe.Kind == string(model.EvGCImage) {
				want = pe.Profile
			} else if pe.Kind == string(model.EvSoftPressure) || pe.Kind == string(model.EvHardPressure) ||
				pe.Kind == string(model.EvGCExited) {
				want = pe.Kind
			}
			if a.keyB != want {
				continue
			}
			d := absInt(a.tick - pe.Tick)
			if d <= window && d < bestDiff {
				bestIdx, bestDiff = i, d
			}
		}
		if bestIdx < 0 {
			return false
		}
		used[bestIdx] = true
		a := acts[bestIdx]
		res.Matched = append(res.Matched, model.MatchedEvent{
			PredTick: pe.Tick, ActTick: a.tick, TickDiff: a.tick - pe.Tick,
			Node: a.keyA, Pod: a.ev.Pod, Profile: a.ev.Profile, Kind: a.kind,
		})
		return true
	}

	for _, pe := range pred {
		if pe.Kind == string(model.EvReschedule) {
			continue // excluded by design (see function doc)
		}
		if !tryMatch(pe) {
			res.OnlyPredicted = append(res.OnlyPredicted, pe)
		}
	}
	for i, a := range acts {
		if !used[i] {
			res.OnlyActual = append(res.OnlyActual, a.ev)
		}
	}
	total := len(res.Matched) + len(res.OnlyPredicted) + len(res.OnlyActual)
	if total > 0 {
		res.MatchRate = float64(len(res.Matched)) / float64(total)
	}

	// Victim-identity metric: compare the multiset of (node, pod) eviction victims,
	// ignoring event kind (Evict vs LimitEvict) and timing, with multiplicity.
	actualV := map[string]int{}
	predV := map[string]int{}
	for _, a := range acts {
		if a.kind == string(model.EvEvict) || a.kind == string(model.EvLimitEvict) {
			actualV[a.keyA+"|"+a.keyB]++
		}
	}
	for _, pe := range pred {
		if pe.Kind == string(model.EvEvict) || pe.Kind == string(model.EvLimitEvict) {
			predV[pe.Node+"|"+pe.Pod]++
		}
	}
	shared := 0
	for k, c := range actualV {
		if pc, ok := predV[k]; ok {
			shared += minInt(c, pc)
		}
	}
	res.ActualVictimCount = sumCount(actualV)
	res.PredictedVictimCount = sumCount(predV)
	res.SharedVictimCount = shared
	denom := res.ActualVictimCount + res.PredictedVictimCount - shared
	if denom > 0 {
		res.VictimIdentityRate = float64(shared) / float64(denom)
	}
	return res
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func sumCount(m map[string]int) int {
	s := 0
	for _, c := range m {
		s += c
	}
	return s
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

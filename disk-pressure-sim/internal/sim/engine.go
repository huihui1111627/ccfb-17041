package sim

import (
	"fmt"
	"math/rand"
	"sort"

	"disksim/internal/model"
)

// Engine is one deterministic cluster simulation.
type Engine struct {
	sc      model.Scenario
	prof    map[string]model.Profile
	rng     *rand.Rand
	nodes   map[string]*model.NodeSnapshot
	pods    map[string]*model.PodSnapshot
	events  []model.Event
	samples map[string][]model.NodeSample
	stats   model.ScenarioStats
	uidSeq  int
	// softPressure counts, per node, consecutive ticks above the soft threshold.
	softRun map[string]int
	// lastEvictTick records the last tick an eviction happened (stabilize detection).
	lastEvictTick int
	hitSoft       map[string]bool
	hitHard       map[string]bool
	// pressureState tracks each node's current band so pressure events fire only
	// on the rising edge (ok -> soft -> hard), not once per tick while pressured.
	pressureState map[string]string
	// lastEvictAt gives each node a disk-pressure taint: after an eviction it does
	// not accept rescheduled pods for evictCooldownTick ticks.
	lastEvictAt map[string]int
}

// evictCooldownTick is how long a freshly-evicting node refuses new pods.
const evictCooldownTick = 30

// ResolveProfiles applies scenario overrides and global knobs to the base library.
func ResolveProfiles(base map[string]model.Profile, sc model.Scenario) map[string]model.Profile {
	out := make(map[string]model.Profile, len(base))
	for k, v := range base {
		if ov, ok := sc.ProfileOverrides[k]; ok {
			v = ov
		}
		if sc.OverrideTmpfs {
			v.UseTmpfs = true
		}
		if sc.LogRotateScale > 1 {
			// Shrink rotation budget: smaller files, fewer retained generations.
			v.LogMaxFile = v.LogMaxFile / float64(sc.LogRotateScale)
			v.LogMaxFiles = (v.LogMaxFiles + sc.LogRotateScale - 1) / sc.LogRotateScale
			if v.LogMaxFiles < 1 {
				v.LogMaxFiles = 1
			}
		}
		out[k] = v
	}
	return out
}

// NewEngine builds the cluster: nodes, initial image stores and pod placement.
func NewEngine(sc model.Scenario) *Engine {
	e := &Engine{
		sc:      sc,
		prof:    ResolveProfiles(BaseProfiles(), sc),
		rng:     rand.New(rand.NewSource(sc.Seed)),
		nodes:   map[string]*model.NodeSnapshot{},
		pods:    map[string]*model.PodSnapshot{},
		samples: map[string][]model.NodeSample{},
		softRun:       map[string]int{},
		hitSoft:       map[string]bool{},
		hitHard:       map[string]bool{},
		pressureState: map[string]string{},
		lastEvictAt:   map[string]int{},
		stats:   model.ScenarioStats{
			EvictionsByProfile: map[string]int{},
			FirstPressureTick:  -1,
			StableTick:         -1,
		},
		lastEvictTick: -1,
	}
	for i := 0; i < sc.NodeCount; i++ {
		name := fmt.Sprintf("node-%02d", i+1)
		e.nodes[name] = &model.NodeSnapshot{
			Name:        name,
			CapacityMiB: sc.NodeCapMiB,
			SoftSince:   -1,
		}
	}
	e.placeInitialPods()
	e.seedUnusedImages()
	return e
}

func (e *Engine) nodeNames() []string {
	names := make([]string, 0, len(e.nodes))
	for n := range e.nodes {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// placeInitialPods scatters replicas round-robin across nodes (deterministic).
func (e *Engine) placeInitialPods() {
	names := e.nodeNames()
	idx := 0
	// Stable deployment order.
	specs := make([]model.DeploymentSpec, len(e.sc.Deployments))
	copy(specs, e.sc.Deployments)
	sort.Slice(specs, func(i, j int) bool { return specs[i].ProfileName < specs[j].ProfileName })
	for _, d := range specs {
		for r := 0; r < d.Replicas; r++ {
			node := names[idx%len(names)]
			idx++
			p := e.newPod(d.ProfileName, node)
			p.Phase = model.PodRunning
			e.pods[p.UID] = p
			e.attachPod(p, node, 0)
		}
	}
}

// seedUnusedImages puts a few extra images on every node so that the
// "reclaim unused images before evicting" stage has real reclaimable content.
// seedUnusedImages gives every node four unused images it does not run yet,
// chosen deterministically (largest images first) so the independent analytical
// predictor can reproduce the exact reclaimable set without sharing engine state.
func (e *Engine) seedUnusedImages() {
	all := make([]model.Profile, 0, len(e.prof))
	for _, p := range e.prof {
		all = append(all, p)
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].ImageMiB != all[j].ImageMiB {
			return all[i].ImageMiB > all[j].ImageMiB
		}
		return all[i].Name < all[j].Name
	})
	for _, n := range e.nodeNames() {
		node := e.nodes[n]
		have := map[string]bool{}
		for _, img := range node.ImageList {
			have[img] = true
		}
		added := 0
		for _, p := range all {
			if added >= 4 {
				break
			}
			if have[p.Name] {
				continue
			}
			node.ImageList = append(node.ImageList, p.Name)
			node.ImagesMiB += p.ImageMiB
			have[p.Name] = true
			added++
		}
		sort.Strings(node.ImageList)
	}
}

func (e *Engine) newPod(profile, node string) *model.PodSnapshot {
	e.uidSeq++
	p := e.prof[profile]
	return &model.PodSnapshot{
		UID:         fmt.Sprintf("pod-%s-%03d", profile, e.uidSeq),
		ProfileName: profile,
		Node:        node,
		Phase:       model.PodPending,
		Tmpfs:       p.UseTmpfs,
	}
}

// attachPod records a pod on a node and pulls its image if absent.
// tick=0 denotes initial placement (no event emitted); otherwise an image-pull
// reschedule event is timestamped at the given tick.
func (e *Engine) attachPod(p *model.PodSnapshot, node string, tick int) {
	n := e.nodes[node]
	have := false
	for _, img := range n.ImageList {
		if img == p.ProfileName {
			have = true
			break
		}
	}
	if !have {
		n.ImageList = append(n.ImageList, p.ProfileName)
		n.ImagesMiB += e.prof[p.ProfileName].ImageMiB
		sort.Strings(n.ImageList)
		if tick > 0 {
			e.record(model.Event{
				Tick: tick, Kind: model.EvReschedule, Node: node, Pod: p.UID,
				Profile: p.ProfileName, AmountMiB: e.prof[p.ProfileName].ImageMiB,
				Reason: "image pull for rescheduled pod",
			})
		}
	}
	n.Pods = append(n.Pods, p.UID)
	p.Node = node
}

// Run executes every tick and returns the persisted scenario result.
func (e *Engine) Run() model.ScenarioResult {
	e.sample(0) // initial state
	for tick := 1; tick <= e.sc.Ticks; tick++ {
		e.growPods(tick)
		e.schedulePending(tick)
		e.enforceLimits(tick)
		e.pressureCycle(tick)
		e.sample(tick)
	}
	if e.lastEvictTick < 0 {
		e.stats.StableTick = 0
	} else {
		e.stats.StableTick = e.lastEvictTick
	}
	return e.buildResult()
}

// ---------- per-tick growth ----------

func (e *Engine) growPods(tick int) {
	// Deterministic UID order.
	uids := e.sortedPodUIDs()
	for _, uid := range uids {
		p := e.pods[uid]
		if p.Phase != model.PodRunning {
			continue
		}
		pr := e.prof[p.ProfileName]
		p.AgeOnNodeTick++

		// Writable layer grows without bound unless reclaimed (this is the runaway vector).
		p.WritableMiB += pr.WritableRate

		// Logs: active file grows; rotate past LogMaxFile, retain LogMaxFiles generations.
		p.ActiveLogMiB += pr.LogRate
		if p.ActiveLogMiB >= pr.LogMaxFile && pr.LogMaxFile > 0 {
			p.LogMiB += p.ActiveLogMiB
			p.ActiveLogMiB = 0
			p.RotatedLogs++
			// Trim oldest generations: total retained log budget = LogMaxFiles * LogMaxFile.
			budget := float64(pr.LogMaxFiles) * pr.LogMaxFile
			if p.LogMiB > budget {
				p.LogMiB = budget
			}
			e.record(model.Event{
				Kind: model.EvRotate, Tick: tick, Node: p.Node, Pod: p.UID,
				Profile: p.ProfileName, AmountMiB: pr.LogMaxFile,
				Reason: fmt.Sprintf("active log reached %.0f MiB; rotated (keep %d files)", pr.LogMaxFile, pr.LogMaxFiles),
			})
		}

		// Temp files: bounded by the profile's own cleanup cycle (TempMax).
		if !p.Tmpfs && pr.TempRate > 0 {
			p.TempMiB += pr.TempRate
			if pr.TempMax > 0 && p.TempMiB > pr.TempMax {
				p.TempMiB = pr.TempMax
			}
		} else if p.Tmpfs && pr.TempRate > 0 {
			// tmpfs grows in RAM; still capped by TempMax but never touches node disk.
			p.TempMiB += pr.TempRate
			if pr.TempMax > 0 && p.TempMiB > pr.TempMax {
				p.TempMiB = pr.TempMax
			}
		}

		// Batch/cron restart: old container becomes an exited container on disk,
		// a fresh container starts with empty writable/log/temp layers.
		if pr.RestartEvery > 0 && p.AgeOnNodeTick >= pr.RestartEvery {
			exited := p.WritableMiB + p.LogMiB + p.ActiveLogMiB
			if !p.Tmpfs {
				exited += p.TempMiB
			}
			p.ExitedMiB += exited
			p.WritableMiB, p.LogMiB, p.ActiveLogMiB, p.TempMiB = 0, 0, 0, 0
			p.AgeOnNodeTick = 0
			p.RestartCount++
			e.record(model.Event{
				Kind: model.EvBatchRestart, Tick: tick, Node: p.Node, Pod: p.UID,
				Profile: p.ProfileName, AmountMiB: exited,
				Reason: "batch cycle finished; exited container layer retained until GC",
			})
		}
	}
}

// ---------- scheduling of evicted (pending) pods ----------

func (e *Engine) schedulePending(tick int) {
	if e.sc.DisableReschedule {
		return // stress scenario: evicted pods never backfill nodes
	}
	pending := make([]*model.PodSnapshot, 0)
	for _, uid := range e.sortedPodUIDs() {
		p := e.pods[uid]
		if p.Phase == model.PodPending && tick-p.PendingSince >= 3 {
			pending = append(pending, p)
		}
	}
	// Higher-priority services are rescheduled first.
	sort.Slice(pending, func(i, j int) bool {
		pi, pj := e.prof[pending[i].ProfileName], e.prof[pending[j].ProfileName]
		if pi.Priority != pj.Priority {
			return pi.Priority > pj.Priority
		}
		return pending[i].UID < pending[j].UID
	})
	for _, p := range pending {
		if p.EvictionCount >= 4 {
			p.Phase = model.PodFailed
			e.record(model.Event{
				Kind: model.EvBackoffFail, Tick: tick, Pod: p.UID, Profile: p.ProfileName,
				Reason: "evicted 3 times; backoff limit exhausted, pod marked Failed",
			})
			continue
		}
		if target := e.pickNode(p, tick); target != "" {
			imgPull := 0.0
			n := e.nodes[target]
			hasImage := false
			for _, img := range n.ImageList {
				if img == p.ProfileName {
					hasImage = true
					break
				}
			}
			if !hasImage {
				imgPull = e.prof[p.ProfileName].ImageMiB
			}
			e.attachPod(p, target, tick) // may add image bytes; its pull event is suppressed below
			p.Phase = model.PodRunning
			p.AgeOnNodeTick = 0
			// Drop the attach-time image-pull event in favor of one combined event.
			if imgPull > 0 && len(e.events) > 0 && e.events[len(e.events)-1].Kind == model.EvReschedule {
				e.events = e.events[:len(e.events)-1]
			}
			e.record(model.Event{
				Kind: model.EvReschedule, Tick: tick, Node: target, Pod: p.UID,
				Profile: p.ProfileName, ToNode: target, AmountMiB: imgPull,
				Reason: fmt.Sprintf("rescheduled after eviction #%d%s", p.EvictionCount,
					map[bool]string{true: " (image pulled)", false: ""}[imgPull > 0]),
			})
			e.stats.Reschedules++
		}
		// If no node fits, the pod stays pending and retries on later ticks.
	}
}

// pickNode chooses the node with the most free disk that can hold the pod's image
// plus a fresh writable layer. It excludes nodes above the soft threshold and
// nodes still inside their post-eviction disk-pressure taint window.
func (e *Engine) pickNode(p *model.PodSnapshot, tick int) string {
	var best string
	var bestFree float64 = -1
	for _, name := range e.nodeNames() {
		n := e.nodes[name]
		usedPct := 100 * n.UsageMiB(e.pods) / n.CapacityMiB
		if usedPct >= e.sc.SoftEvictPct {
			continue // pressured nodes do not accept rescheduled pods
		}
		if at, ok := e.lastEvictAt[name]; ok && tick-at < evictCooldownTick {
			continue // disk-pressure taint still active
		}
		used := n.UsageMiB(e.pods)
		need := 0.0
		hasImage := false
		for _, img := range n.ImageList {
			if img == p.ProfileName {
				hasImage = true
				break
			}
		}
		if !hasImage {
			need += e.prof[p.ProfileName].ImageMiB
		}
		free := n.CapacityMiB - used - need
		if free < 0 {
			continue
		}
		if free > bestFree {
			bestFree, best = free, name
		}
	}
	return best
}

// ---------- per-pod ephemeral storage limit enforcement ----------

// enforceLimits mirrors the kubelet behavior that fires independently of node
// pressure: a pod exceeding its own ephemeral-storage limit is evicted immediately.
func (e *Engine) enforceLimits(tick int) {
	if !e.sc.EnforcePodStorageLimit {
		return
	}
	for _, name := range e.nodeNames() {
		n := e.nodes[name]
		for _, uid := range append([]string(nil), n.Pods...) {
			p := e.pods[uid]
			if p == nil || p.Phase != model.PodRunning {
				continue
			}
			pr := e.prof[p.ProfileName]
			if pr.StorageLimitMiB <= 0 {
				continue
			}
			usage := p.EphemeralUsage()
			if usage > pr.StorageLimitMiB {
				reason := fmt.Sprintf(
					"per-pod ephemeral storage limit exceeded: usage %.0f MiB > limit %.0f MiB (QoS %s)",
					usage, pr.StorageLimitMiB, pr.QoSClass())
				e.evictPod(tick, n, p, model.EvLimitEvict, reason)
				e.stats.LimitEvictions++
				break // node's pod list changed; continue with next node
			}
		}
	}
}

// ---------- node disk-pressure cycle ----------

func (e *Engine) pressureCycle(tick int) {
	for _, name := range e.nodeNames() {
		n := e.nodes[name]
		used := n.UsageMiB(e.pods)
		pct := 100 * used / n.CapacityMiB
		hard := e.sc.HardEvictPct
		soft := e.sc.SoftEvictPct

		// Classify the current band and emit an event only on a rising edge.
		var band string
		switch {
		case pct >= hard:
			band = "hard"
		case pct >= soft:
			band = "soft"
		default:
			band = "ok"
		}
		prev := e.pressureState[name]
		if band != prev {
			if band == "hard" {
				if e.stats.FirstPressureTick < 0 {
					e.stats.FirstPressureTick = tick
				}
				e.markPressure(name, tick, model.EvHardPressure, pct)
			} else if band == "soft" && prev != "hard" {
				if e.stats.FirstPressureTick < 0 {
					e.stats.FirstPressureTick = tick
				}
				e.markPressure(name, tick, model.EvSoftPressure, pct)
			}
			e.pressureState[name] = band
		}

		if band == "ok" {
			e.softRun[name] = 0
			n.SoftSince = -1
			continue
		}

		// Hard threshold: immediate eviction, no grace period. Reclaims continue
		// every tick while the node stays hard, but the marker event fires once.
		if band == "hard" {
			e.relieve(tick, n, true)
			continue
		}

		// Soft threshold: consecutive ticks must exceed the threshold for the grace period.
		if e.softRun[name] == 0 {
			n.SoftSince = tick
		}
		e.softRun[name]++
		if e.softRun[name] >= e.sc.SoftGraceTick {
			e.relieve(tick, n, false)
		}
	}
}

func (e *Engine) markPressure(node string, tick int, kind model.EventKind, pct float64) {
	if kind == model.EvHardPressure {
		if !e.hitHard[node] {
			e.hitHard[node] = true
			e.stats.NodesHitHard++
		}
	} else {
		if !e.hitSoft[node] {
			e.hitSoft[node] = true
			e.stats.NodesHitSoft++
		}
	}
	label := "soft"
	if kind == model.EvHardPressure {
		label = "hard"
	}
	e.record(model.Event{
		Kind: kind, Tick: tick, Node: node, AmountMiB: pct,
		Reason: fmt.Sprintf("node disk usage %.1f%% crossed %s threshold", pct, label),
	})
}

// relieve runs the real reclaim sequence: GC first, eviction only if GC is insufficient.
func (e *Engine) relieve(tick int, n *model.NodeSnapshot, hard bool) {
	// Stage 1: delete unused images (largest first).
	if e.sc.GCUnusedImages {
		e.gcImages(tick, n)
		if n.UsageMiB(e.pods)/n.CapacityMiB*100 < e.threshold(hard) {
			return
		}
	}
	// Stage 2: remove exited/dead containers.
	if e.sc.GCExitedContainers {
		e.gcExited(tick, n)
		if n.UsageMiB(e.pods)/n.CapacityMiB*100 < e.threshold(hard) {
			return
		}
	}
	// Stage 3: evict one pod per pass. The pressure loop re-enters next tick
	// (or again immediately for hard pressure below).
	e.evictRanked(tick, n, hard)

	// Hard pressure keeps reclaiming within the same tick until below hard threshold.
	if hard && n.UsageMiB(e.pods)/n.CapacityMiB*100 >= e.sc.HardEvictPct {
		e.relieve(tick, n, hard)
	}
}

func (e *Engine) threshold(hard bool) float64 {
	if hard {
		return e.sc.HardEvictPct
	}
	return e.sc.SoftEvictPct
}

// gcImages deletes images no running or present pod on the node uses, largest first.
func (e *Engine) gcImages(tick int, n *model.NodeSnapshot) {
	used := map[string]bool{}
	for _, uid := range n.Pods {
		if p, ok := e.pods[uid]; ok && p.Phase == model.PodRunning {
			used[p.ProfileName] = true
		}
	}
	type cand struct {
		name string
		size float64
	}
	var cands []cand
	for _, img := range n.ImageList {
		if !used[img] {
			cands = append(cands, cand{img, e.prof[img].ImageMiB})
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].size != cands[j].size {
			return cands[i].size > cands[j].size
		}
		return cands[i].name < cands[j].name
	})
	deleted := map[string]bool{}
	reclaimed := 0.0
	for _, c := range cands {
		if n.UsageMiB(e.pods)/n.CapacityMiB*100 < e.sc.SoftEvictPct {
			break
		}
		deleted[c.name] = true
		n.ImagesMiB -= c.size
		reclaimed += c.size
		e.record(model.Event{
			Kind: model.EvGCImage, Tick: tick, Node: n.Name, Profile: c.name,
			AmountMiB: c.size,
			Reason: fmt.Sprintf("image %s unused on node; reclaimed before eviction", c.name),
		})
	}
	kept := make([]string, 0, len(n.ImageList))
	for _, img := range n.ImageList {
		if !deleted[img] {
			kept = append(kept, img)
		}
	}
	n.ImageList = kept
	e.stats.GCReclaimedMiB += reclaimed
}

// gcExited removes dead container layers (including batch restarts and failed pods).
func (e *Engine) gcExited(tick int, n *model.NodeSnapshot) {
	for _, uid := range append([]string(nil), n.Pods...) {
		p := e.pods[uid]
		if p == nil {
			continue
		}
		if p.ExitedMiB > 0 {
			amount := p.ExitedMiB
			p.ExitedMiB = 0
			e.stats.GCReclaimedMiB += amount
			e.record(model.Event{
				Kind: model.EvGCExited, Tick: tick, Node: n.Name, Pod: p.UID,
				Profile: p.ProfileName, AmountMiB: amount,
				Reason: "exited container layer reclaimed",
			})
		}
		if p.Phase == model.PodFailed {
			n.Pods = removeString(n.Pods, uid)
		}
		if n.UsageMiB(e.pods)/n.CapacityMiB*100 < e.sc.SoftEvictPct {
			return
		}
	}
}

// rankScore implements the kubelet-style eviction ordering.
//
//  1. QoS tier: BestEffort < Burstable < Guaranteed (BestEffort dies first).
//  2. PriorityClass: lower priority value first.
//  3. Over-request ratio: actual usage / declared request, biggest overage first.
//     BestEffort pods have no request: their whole usage counts as overage.
//  4. Deterministic UID tiebreak.
type rankScore struct {
	pod      *model.PodSnapshot
	qosRank  int
	priority int
	overage  float64
	usage    float64
}

func (e *Engine) score(p *model.PodSnapshot) rankScore {
	pr := e.prof[p.ProfileName]
	usage := p.EphemeralUsage()
	qr := map[model.QoS]int{model.QoSBestEffort: 0, model.QoSBurstable: 1, model.QoSGuaranteed: 2}[pr.QoSClass()]
	over := usage
	if pr.StorageRequestMiB > 0 {
		over = usage / pr.StorageRequestMiB
	}
	return rankScore{pod: p, qosRank: qr, priority: pr.Priority, overage: over, usage: usage}
}

// evictRanked picks exactly one pod under the ranking rules and evicts it.
func (e *Engine) evictRanked(tick int, n *model.NodeSnapshot, hard bool) {
	var cands []rankScore
	for _, uid := range n.Pods {
		p := e.pods[uid]
		if p != nil && p.Phase == model.PodRunning {
			cands = append(cands, e.score(p))
		}
	}
	if len(cands) == 0 {
		return
	}
	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.qosRank != b.qosRank {
			return a.qosRank < b.qosRank
		}
		if a.priority != b.priority {
			return a.priority < b.priority
		}
		if a.overage != b.overage {
			return a.overage > b.overage
		}
		return a.pod.UID < b.pod.UID
	})
	victim := cands[0]
	p := victim.pod
	pr := e.prof[p.ProfileName]
	reason := fmt.Sprintf(
		"ranked first: QoS=%s (tier %d/3), priority=%d, usage=%.0f MiB, request=%.0f MiB, over-request ratio=%.2f; hard=%v",
		pr.QoSClass(), victim.qosRank+1, pr.Priority, victim.usage, pr.StorageRequestMiB, victim.overage, hard)
	e.evictPod(tick, n, p, model.EvEvict, reason)
}

// evictPod removes a pod's disk footprint from the node and marks it pending for
// rescheduling elsewhere — the mechanism that propagates disk pressure cluster-wide.
func (e *Engine) evictPod(tick int, n *model.NodeSnapshot, p *model.PodSnapshot, kind model.EventKind, reason string) {
	amount := p.EphemeralUsage()
	n.Pods = removeString(n.Pods, p.UID)
	p.Phase = model.PodPending
	p.PendingSince = tick
	p.Node = ""
	p.EvictionCount++
	p.WritableMiB, p.LogMiB, p.ActiveLogMiB, p.TempMiB, p.ExitedMiB = 0, 0, 0, 0, 0
	p.AgeOnNodeTick = 0
	e.stats.TotalEvictions++
	if kind == model.EvEvict {
		e.stats.EvictionsByProfile[p.ProfileName]++
	}
	if e.prof[p.ProfileName].Kind == "core" {
		e.stats.CoreEvictions++
	}
	e.lastEvictTick = tick
	e.lastEvictAt[n.Name] = tick
	e.record(model.Event{
		Kind: kind, Tick: tick, Node: n.Name, Pod: p.UID, Profile: p.ProfileName,
		AmountMiB: amount, Reason: reason,
	})
}

// ---------- helpers ----------

func (e *Engine) record(ev model.Event) {
	if ev.Time == "" {
		ev.Time = model.FormatTick(ev.Tick)
	}
	e.events = append(e.events, ev)
}

func (e *Engine) sortedPodUIDs() []string {
	uids := make([]string, 0, len(e.pods))
	for uid := range e.pods {
		uids = append(uids, uid)
	}
	sort.Strings(uids)
	return uids
}

func removeString(s []string, v string) []string {
	out := s[:0]
	for _, x := range s {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}

// sample records one stacked-area point per node.
func (e *Engine) sample(tick int) {
	var clusterUsed, clusterCap float64
	for _, name := range e.nodeNames() {
		n := e.nodes[name]
		var writable, logs, temp float64
		for _, uid := range n.Pods {
			p := e.pods[uid]
			if p == nil {
				continue
			}
			writable += p.WritableMiB + p.ExitedMiB
			logs += p.LogMiB + p.ActiveLogMiB
			if !p.Tmpfs {
				temp += p.TempMiB
			}
		}
		total := n.ImagesMiB + writable + logs + temp
		s := model.NodeSample{
			Tick: tick, Time: model.FormatTick(tick),
			Images: n.ImagesMiB, Writable: writable, Logs: logs, Temp: temp,
			Total: total,
			SoftLine: n.CapacityMiB * e.sc.SoftEvictPct / 100,
			HardLine: n.CapacityMiB * e.sc.HardEvictPct / 100,
		}
		e.samples[name] = append(e.samples[name], s)
		clusterUsed += total
		clusterCap += n.CapacityMiB
	}
	if pct := 100 * clusterUsed / clusterCap; pct > e.stats.MaxClusterUsedPct {
		e.stats.MaxClusterUsedPct = pct
	}
}

func (e *Engine) buildResult() model.ScenarioResult {
	nodes := make([]model.NodeSnapshot, 0, len(e.nodes))
	for _, name := range e.nodeNames() {
		nodes = append(nodes, *e.nodes[name])
	}
	pods := make([]model.PodSnapshot, 0, len(e.pods))
	for _, uid := range e.sortedPodUIDs() {
		pods = append(pods, *e.pods[uid])
	}
	return model.ScenarioResult{
		Scenario:    e.sc,
		Events:      e.events,
		NodeSamples: e.samples,
		FinalNodes:  nodes,
		FinalPods:   pods,
		Stats:       e.stats,
	}
}

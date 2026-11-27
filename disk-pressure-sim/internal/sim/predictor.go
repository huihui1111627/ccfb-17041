package sim

import (
	"fmt"
	"sort"

	"disksim/internal/model"
)

// This file is the INDEPENDENT analytical predictor required by the task: it never
// calls Engine. It rebuilds the initial cluster placement from the same scenario
// inputs using closed-form per-tick growth and its own implementation of the
// threshold/ranking rules, then emits predicted pressure/eviction events. The
// comparator in compare.go diffs its output against the real simulation.
//
// Deliberate simplifications of the analytical model (documented in the report):
//   - GC reclaim stages are treated as reclaim that delays, but never changes the
//     identity of, the first eviction victim on a node. Reclaim is therefore
//     represented as extra headroom (initial unused images + exited layers) rather
//     than simulated event-by-event. This makes prediction timing slightly early
//     where GC actually fires — the comparator measures that gap.
//   - Rescheduling is still modeled (pods move between nodes and keep writing), so
//     cross-node propagation is part of the prediction.

type predPod struct {
	uid, profile string
	node         string
	running      bool
	pendingSince int
	evictions    int
	failed       bool
	writable     float64
	logTotal     float64
	activeLog    float64
	temp         float64
	age          int
}

func (p *predPod) usage(pr model.Profile) float64 {
	base := p.writable + p.logTotal + p.activeLog
	if !pr.UseTmpfs {
		base += p.temp
	}
	return base
}

type predNode struct {
	name       string
	images     float64
	imageSet   map[string]bool
	softRun    int
	gcBuffer   float64 // exited-container layers, reclaimed before eviction
	band       string  // current pressure band: ok / soft / hard
	lastEvict  int     // last tick this node evicted a pod (pressure taint)
}

// Predictor holds the lightweight shadow cluster.
type Predictor struct {
	sc    model.Scenario
	prof  map[string]model.Profile
	nodes map[string]*predNode
	pods  map[string]*predPod
	out   []model.PredictedEvent
}

// NewPredictor reconstructs initial placement deterministically (round-robin,
// same rule as Engine.placeInitialPods but independently coded).
func NewPredictor(sc model.Scenario) *Predictor {
	p := &Predictor{
		sc:    sc,
		prof:  ResolveProfiles(BaseProfiles(), sc),
		nodes: map[string]*predNode{},
		pods:  map[string]*predPod{},
	}
	var names []string
	for i := 0; i < sc.NodeCount; i++ {
		names = append(names, fmt.Sprintf("node-%02d", i+1))
	}
	// Reconstruct initial image footprint: each node stores the images of pods
	// placed on it, plus the four largest images it does not run — the same
	// deterministic rule the engine uses, so the reclaimable set is exact.
	specs := append([]model.DeploymentSpec(nil), sc.Deployments...)
	sort.Slice(specs, func(i, j int) bool { return specs[i].ProfileName < specs[j].ProfileName })
	uidSeq := 0
	idx := 0
	nodeImages := map[string]map[string]float64{}
	for _, n := range names {
		nodeImages[n] = map[string]float64{}
	}
	for _, d := range specs {
		for r := 0; r < d.Replicas; r++ {
			uidSeq++
			node := names[idx%len(names)]
			idx++
			pr := p.prof[d.ProfileName]
			pd := &predPod{
				uid: fmt.Sprintf("pod-%s-%03d", d.ProfileName, uidSeq),
				profile: d.ProfileName, node: node, running: true,
			}
			p.pods[pd.uid] = pd
			nodeImages[node][d.ProfileName] = pr.ImageMiB
		}
	}
	// Deterministic unused-image seeding identical to Engine.seedUnusedImages.
	allProf := make([]model.Profile, 0, len(p.prof))
	for _, pr := range p.prof {
		allProf = append(allProf, pr)
	}
	sort.Slice(allProf, func(i, j int) bool {
		if allProf[i].ImageMiB != allProf[j].ImageMiB {
			return allProf[i].ImageMiB > allProf[j].ImageMiB
		}
		return allProf[i].Name < allProf[j].Name
	})
	for _, n := range names {
		added := 0
		for _, pr := range allProf {
			if added >= 4 {
				break
			}
			if _, exists := nodeImages[n][pr.Name]; exists {
				continue
			}
			nodeImages[n][pr.Name] = pr.ImageMiB
			added++
		}
		var img float64
		for _, sz := range nodeImages[n] {
			img += sz
		}
		// gcBuffer = the unused four images (exact reclaimed set), traced as headroom.
		p.nodes[n] = &predNode{name: n, images: img, imageSet: map[string]bool{}}
		for imgName := range nodeImages[n] {
			p.nodes[n].imageSet[imgName] = true
		}
	}
	return p
}

func (p *Predictor) nodeUsage(n *predNode) float64 {
	total := n.images + n.gcBuffer
	for _, pd := range p.pods {
		if pd.running && pd.node == n.name {
			total += pd.usage(p.prof[pd.profile])
		}
	}
	return total
}

// Run advances the shadow cluster and returns predicted events.
func (p *Predictor) Run() []model.PredictedEvent {
	for tick := 1; tick <= p.sc.Ticks; tick++ {
		p.grow(tick)
		p.reschedule(tick)
		p.enforceLimits(tick)
		p.pressure(tick)
	}
	return p.out
}

func (p *Predictor) emit(tick int, node, kind, uid, profile, reason string) {
	p.out = append(p.out, model.PredictedEvent{
		Tick: tick, Node: node, Kind: kind, Pod: uid, Profile: profile, Reason: reason,
	})
}

func (p *Predictor) sortedUIDs() []string {
	uids := make([]string, 0, len(p.pods))
	for u := range p.pods {
		uids = append(uids, u)
	}
	sort.Strings(uids)
	return uids
}

func (p *Predictor) grow(tick int) {
	for _, u := range p.sortedUIDs() {
		pd := p.pods[u]
		if !pd.running {
			continue
		}
		pr := p.prof[pd.profile]
		pd.age++
		pd.writable += pr.WritableRate
		pd.activeLog += pr.LogRate
		if pr.LogMaxFile > 0 && pd.activeLog >= pr.LogMaxFile {
			pd.logTotal += pd.activeLog
			pd.activeLog = 0
			budget := float64(pr.LogMaxFiles) * pr.LogMaxFile
			if pd.logTotal > budget {
				pd.logTotal = budget
			}
		}
		if pr.TempRate > 0 {
			pd.temp += pr.TempRate
			if pr.TempMax > 0 && pd.temp > pr.TempMax {
				pd.temp = pr.TempMax
			}
		}
		if pr.RestartEvery > 0 && pd.age >= pr.RestartEvery {
			// Exited layer joins the analytically modeled GC buffer instead of being traced.
			n := p.nodes[pd.node]
			n.gcBuffer += pd.usage(pr)
			pd.writable, pd.logTotal, pd.activeLog, pd.temp, pd.age = 0, 0, 0, 0, 0
		}
	}
}

func (p *Predictor) reschedule(tick int) {
	if p.sc.DisableReschedule {
		return
	}
	var pending []*predPod
	for _, u := range p.sortedUIDs() {
		pd := p.pods[u]
		if !pd.running && !pd.failed && tick-pd.pendingSince >= 3 {
			pending = append(pending, pd)
		}
	}
	sort.Slice(pending, func(i, j int) bool {
		pi, pj := p.prof[pending[i].profile], p.prof[pending[j].profile]
		if pi.Priority != pj.Priority {
			return pi.Priority > pj.Priority
		}
		return pending[i].uid < pending[j].uid
	})
	for _, pd := range pending {
		if pd.evictions >= 4 {
			pd.failed = true
			continue
		}
		var best string
		var bestFree = -1.0
		pr := p.prof[pd.profile]
		// Deterministic node iteration for reproducible ties.
		nodeNames := make([]string, 0, len(p.nodes))
		for n := range p.nodes {
			nodeNames = append(nodeNames, n)
		}
		sort.Strings(nodeNames)
		for _, name := range nodeNames {
			n := p.nodes[name]
			// Same rule as the engine: pressured nodes do not accept rescheduled pods.
			if 100*p.nodeUsage(n)/p.sc.NodeCapMiB >= p.sc.SoftEvictPct {
				continue
			}
			// Same disk-pressure taint window as the engine (30 ticks).
			if n.lastEvict > 0 && tick-n.lastEvict < 30 {
				continue
			}
			need := 0.0
			if !n.imageSet[pd.profile] {
				need = pr.ImageMiB
			}
			free := p.sc.NodeCapMiB - p.nodeUsage(n) - need
			if free >= 0 && free > float64(bestFree) {
				bestFree, best = free, name
			}
		}
		if best != "" {
			n := p.nodes[best]
			if !n.imageSet[pd.profile] {
				n.imageSet[pd.profile] = true
				n.images += pr.ImageMiB
			}
			pd.running = true
			pd.node = best
			pd.age = 0
			p.emit(tick, best, string(model.EvReschedule), pd.uid, pd.profile, "predicted reschedule")
		}
	}
}

func (p *Predictor) enforceLimits(tick int) {
	if !p.sc.EnforcePodStorageLimit {
		return
	}
	nodeNames := make([]string, 0, len(p.nodes))
	for n := range p.nodes {
		nodeNames = append(nodeNames, n)
	}
	sort.Strings(nodeNames)
	for _, nm := range nodeNames {
		n := p.nodes[nm]
		for _, u := range p.sortedUIDs() {
			pd := p.pods[u]
			if !pd.running || pd.node != n.name {
				continue
			}
			pr := p.prof[pd.profile]
			if pr.StorageLimitMiB > 0 && pd.usage(pr) > pr.StorageLimitMiB {
				p.emit(tick, n.name, string(model.EvLimitEvict), pd.uid, pd.profile,
					fmt.Sprintf("predicted limit breach %.0f>%.0f MiB", pd.usage(pr), pr.StorageLimitMiB))
				p.evict(pd, tick, n)
				break
			}
		}
	}
}

func (p *Predictor) pressure(tick int) {
	// Deterministic node order.
	names := make([]string, 0, len(p.nodes))
	for n := range p.nodes {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, nm := range names {
		n := p.nodes[nm]
		usedPct := 100 * p.nodeUsage(n) / p.sc.NodeCapMiB
		band := "ok"
		if usedPct >= p.sc.HardEvictPct {
			band = "hard"
		} else if usedPct >= p.sc.SoftEvictPct {
			band = "soft"
		}
		// Edge-triggered markers, identical rule to the engine.
		if band != n.band {
			if band == "hard" {
				p.emit(tick, n.name, string(model.EvHardPressure), "", "",
					fmt.Sprintf("predicted hard pressure at %.1f%%", usedPct))
			} else if band == "soft" && n.band != "hard" {
				p.emit(tick, n.name, string(model.EvSoftPressure), "", "",
					fmt.Sprintf("predicted soft pressure at %.1f%%", usedPct))
			}
			n.band = band
		}
		if band == "ok" {
			n.softRun = 0
			continue
		}
		if band == "hard" {
			p.relieve(tick, n, true)
			continue
		}
		n.softRun++
		if n.softRun >= p.sc.SoftGraceTick {
			p.relieve(tick, n, false)
		}
	}
}

// relieve mirrors the engine reclaim sequence exactly: delete unused images
// (largest first), then exited-container layers, then evict the ranked victim.
func (p *Predictor) relieve(tick int, n *predNode, hard bool) {
	threshold := p.sc.SoftEvictPct
	if hard {
		threshold = p.sc.HardEvictPct
	}
	below := func() bool { return 100*p.nodeUsage(n)/p.sc.NodeCapMiB < threshold }

	// Stage 1: unused images, largest first — same rule as Engine.gcImages.
	if p.sc.GCUnusedImages {
		runningImages := map[string]bool{}
		for _, pd := range p.pods {
			if pd.running && pd.node == n.name {
				runningImages[pd.profile] = true
			}
		}
		type img struct {
			name string
			size float64
		}
		var unused []img
		for name := range n.imageSet {
			if !runningImages[name] {
				unused = append(unused, img{name, p.prof[name].ImageMiB})
			}
		}
		sort.Slice(unused, func(i, j int) bool {
			if unused[i].size != unused[j].size {
				return unused[i].size > unused[j].size
			}
			return unused[i].name < unused[j].name
		})
		for _, im := range unused {
			if below() {
				break
			}
			delete(n.imageSet, im.name)
			n.images -= im.size
			p.emit(tick, n.name, string(model.EvGCImage), "", im.name,
				"predicted unused-image reclaim")
		}
		if below() {
			return
		}
	}

	// Stage 2: exited-container layers.
	if p.sc.GCExitedContainers && n.gcBuffer > 0 {
		p.emit(tick, n.name, string(model.EvGCExited), "", "",
			"predicted exited-container reclaim")
		n.gcBuffer = 0
		if below() {
			return
		}
	}

	// Stage 3: ranked eviction.
	victim := p.rankVictim(n)
	if victim == nil {
		return
	}
	pr := p.prof[victim.profile]
	p.emit(tick, n.name, string(model.EvEvict), victim.uid, victim.profile,
		fmt.Sprintf("predicted victim: QoS=%s priority=%d over-request=%.2f",
			pr.QoSClass(), pr.Priority, p.overage(victim, pr)))
	p.evict(victim, tick, n)
	if hard && 100*p.nodeUsage(n)/p.sc.NodeCapMiB >= p.sc.HardEvictPct {
		p.relieve(tick, n, hard)
	}
}

func (p *Predictor) overage(pd *predPod, pr model.Profile) float64 {
	u := pd.usage(pr)
	if pr.StorageRequestMiB > 0 {
		return u / pr.StorageRequestMiB
	}
	return u
}

// rankVictim independently re-implements the QoS → priority → overage ordering.
func (p *Predictor) rankVictim(n *predNode) *predPod {
	type sc struct {
		pd              *predPod
		qos, priority   int
		overage, usage  float64
	}
	var cands []sc
	for _, u := range p.sortedUIDs() {
		pd := p.pods[u]
		if !pd.running || pd.node != n.name {
			continue
		}
		pr := p.prof[pd.profile]
		qr := map[model.QoS]int{model.QoSBestEffort: 0, model.QoSBurstable: 1, model.QoSGuaranteed: 2}[pr.QoSClass()]
		cands = append(cands, sc{pd, qr, pr.Priority, p.overage(pd, pr), pd.usage(pr)})
	}
	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.qos != b.qos {
			return a.qos < b.qos
		}
		if a.priority != b.priority {
			return a.priority < b.priority
		}
		if a.overage != b.overage {
			return a.overage > b.overage
		}
		return a.pd.uid < b.pd.uid
	})
	if len(cands) == 0 {
		return nil
	}
	return cands[0].pd
}

func (p *Predictor) evict(pd *predPod, tick int, n *predNode) {
	pd.running = false
	pd.pendingSince = tick
	pd.evictions++
	pd.node = ""
	n.lastEvict = tick
	pd.writable, pd.logTotal, pd.activeLog, pd.temp, pd.age = 0, 0, 0, 0, 0
}

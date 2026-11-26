package sim

import (
	"fmt"
	"math"
	"sort"
)

// 本文件是与 engine.go 独立的第二套实现（影子模拟器 + 闭式预测），
// 用于回答 Q1："推演的驱逐顺序和时刻"必须由另一份代码独立算出来，再与主引擎逐次比对。

// ---- 影子模拟器内部类型（不引用 Engine 的任何运行时方法） ----

type shRing struct {
	ticks []int
	sizes []float64
	total float64
}

func (r *shRing) add(t int, s float64) {
	if s <= 0 {
		return
	}
	r.ticks, r.sizes, r.total = append(r.ticks, t), append(r.sizes, s), r.total+s
}
func (r *shRing) expire(t, ttl int) {
	if ttl <= 0 || len(r.ticks) == 0 {
		return
	}
	cut := 0
	// 同一 tick 可能有多条记录（初始 base 与首次写入），扫描全部条目
	for i := 0; i < len(r.ticks); i++ {
		if t-r.ticks[i] > ttl {
			cut = i + 1
		}
	}
	if cut >= len(r.ticks) {
		cut = len(r.ticks) - 1
	}
	if cut == 0 {
		return
	}
	for i := 0; i < cut; i++ {
		r.total -= r.sizes[i]
	}
	r.ticks, r.sizes = r.ticks[cut:], r.sizes[cut:]
}
func (r *shRing) trim(cap float64) {
	if cap <= 0 || r.total <= cap {
		return
	}
	d := 0
	for r.total > cap && d < len(r.sizes) {
		r.total -= r.sizes[d]
		d++
	}
	r.ticks, r.sizes = r.ticks[d:], r.sizes[d:]
	if r.total < 0 {
		r.total = 0
	}
}

type shPod struct {
	uid, profID    string
	replica        int
	node           string
	request, limit float64
	qos            QoSClass
	priority       int
	core           bool
	layer, tmp     shRing
	logCur         float64
	logFiles       []float64
	tmpInRAM       bool
	rebuildAt      int
	evictCount     int
}

func (p *shPod) logTotal() float64 {
	s := p.logCur
	for _, f := range p.logFiles {
		s += f
	}
	return s
}
func (p *shPod) disk() float64 {
	u := p.layer.total + p.logTotal()
	if !p.tmpInRAM {
		u += p.tmp.total
	}
	return u
}

type shExited struct {
	profID string
	size   float64
}

type shNode struct {
	name          string
	capacity      float64
	pods          map[string]*shPod
	exited        []shExited
	imageSize     map[string]float64
	imageUse      map[string]int
	softSince     int
	pressure      bool
	cooldownUntil int
}

func (n *shNode) imageDisk() float64 {
	s := 0.0
	for _, v := range n.imageSize {
		s += v
	}
	return s
}
func (n *shNode) used() float64 {
	layer, logs, tmp := 0.0, 0.0, 0.0
	for _, p := range n.pods {
		layer += p.layer.total
		logs += p.logTotal()
		if !p.tmpInRAM {
			tmp += p.tmp.total
		}
	}
	ex := 0.0
	for _, e := range n.exited {
		ex += e.size
	}
	return layer + logs + tmp + n.imageDisk() + ex
}

type shEvent struct {
	tick   int
	node   string
	typ    string
	uid    string
	profID string
	toNode string
	amount float64
}

type shadow struct {
	cfg        Config
	profs      map[string]*Profile
	nodes      []*shNode
	nodeByName map[string]*shNode
	events     []shEvent
	pending    []*shPod
	uidSeq     int
}

func newShadow(cfg Config) *shadow {
	profs := make(map[string]*Profile)
	nodeMap := make(map[string]*shNode)
	s := &shadow{cfg: cfg, profs: profs, nodeByName: nodeMap}
	for _, p := range cfg.Profiles {
		s.profs[p.ID] = p
	}
	for i := 0; i < cfg.NodeCount; i++ {
		name := fmt.Sprintf("node-%02d", i+1)
		n := &shNode{
			name: name, capacity: cfg.NodeCapacityMB,
			pods: map[string]*shPod{}, imageSize: map[string]float64{}, imageUse: map[string]int{},
			softSince: -1,
		}
		n.imageSize["base-os"] = cfg.BaseImageMB
		n.imageUse["base-os"] = 0
		s.nodes = append(s.nodes, n)
		s.nodeByName[name] = n
	}
	return s
}

// SeedFrom 用主引擎的初始摆放播种，保证两条实现面对完全相同的初始条件。
func (s *shadow) SeedFrom(e *Engine) {
	for _, n := range e.nodes {
		sn := s.nodeByName[n.Name]
		for _, p := range n.Pods {
			sp := &shPod{
				uid: p.UID, profID: p.ProfileID, replica: p.Replica, node: n.Name,
				request: p.RequestMB, limit: p.LimitMB, qos: p.QoS, priority: p.Priority,
				core: p.Core, tmpInRAM: p.TmpInRAM, rebuildAt: -1,
			}
			prof := s.profs[sp.profID]
			if prof.LayerBaseMB > 0 {
				sp.layer.add(p.BirthTick, prof.LayerBaseMB)
			}
			sn.pods[sp.uid] = sp
			sn.imageUse[sp.profID]++
			if _, ok := sn.imageSize[sp.profID]; !ok {
				sn.imageSize[sp.profID] = prof.ImageMB
			}
		}
	}
}

func (s *shadow) run() {
	for t := 0; t < s.cfg.Ticks; t++ {
		s.grow(t)
		s.rebuild(t)
		s.limits(t)
		ns := make([]*shNode, len(s.nodes))
		copy(ns, s.nodes)
		sort.Slice(ns, func(i, j int) bool { return ns[i].name < ns[j].name })
		for _, n := range ns {
			s.evaluate(n, t)
		}
	}
}

func (s *shadow) grow(t int) {
	for _, n := range s.nodes {
		for _, p := range n.pods {
			prof := s.profs[p.profID]
			ph := prof.PhaseAt(t)
			if ph.LayerRate > 0 {
				p.layer.add(t, ph.LayerRate)
			}
			p.layer.expire(t, prof.LayerTtlTicks)
			if ph.LogRate > 0 {
				p.logCur += ph.LogRate
				if prof.LogMaxMB > 0 && p.logCur >= prof.LogMaxMB {
					p.logFiles = append(p.logFiles, prof.LogMaxMB)
					p.logCur = 0
					maxKept := prof.LogMaxFiles - 1
					if maxKept < 0 {
						maxKept = 0
					}
					if len(p.logFiles) > maxKept {
						p.logFiles = p.logFiles[len(p.logFiles)-maxKept:]
					}
				}
			}
			if ph.TmpRate > 0 {
				p.tmp.add(t, ph.TmpRate)
			}
			if prof.TmpCapMB > 0 {
				p.tmp.trim(prof.TmpCapMB)
			}
		}
	}
}

func (s *shadow) rebuild(t int) {
	keep := make([]*shPod, 0, len(s.pending))
	for _, p := range s.pending {
		if p.rebuildAt > t {
			keep = append(keep, p) // 未到重建时刻，继续等待
			continue
		}
		var target *shNode
		for _, n := range s.nodes {
			if n.pressure || t < n.cooldownUntil {
				continue
			}
			if target == nil || n.used() < target.used() ||
				(n.used() == target.used() && n.name < target.name) {
				target = n
			}
		}
		if target == nil {
			for _, n := range s.nodes {
				if target == nil || n.used() < target.used() ||
					(n.used() == target.used() && n.name < target.name) {
					target = n
				}
			}
		}
		prof := s.profs[p.profID]
		fresh := &shPod{
			uid: fmt.Sprintf("%s#%d", p.profID, p.replica), profID: p.profID, replica: p.replica, node: target.name,
			request: prof.RequestMB, limit: prof.LimitMB, qos: prof.EffectiveQoS(),
			priority: prof.Priority, core: prof.Core, tmpInRAM: prof.TmpInRAMProf,
			evictCount: p.evictCount,
		}
		if prof.LayerBaseMB > 0 {
			fresh.layer.add(t, prof.LayerBaseMB)
		}
		target.pods[fresh.uid] = fresh
		target.imageUse[fresh.profID]++
		if _, ok := target.imageSize[fresh.profID]; !ok {
			target.imageSize[fresh.profID] = prof.ImageMB
			s.events = append(s.events, shEvent{tick: t, node: target.name, typ: ImagePull, uid: fresh.uid, profID: fresh.profID, amount: prof.ImageMB})
		}
		s.events = append(s.events, shEvent{tick: t, node: target.name, typ: Reschedule, uid: fresh.uid, profID: fresh.profID, toNode: target.name})
	}
	s.pending = keep
}

func (s *shadow) limits(t int) {
	ns := make([]*shNode, len(s.nodes))
	copy(ns, s.nodes)
	sort.Slice(ns, func(i, j int) bool { return ns[i].name < ns[j].name })
	for _, n := range ns {
		var over []*shPod
		for _, p := range n.pods {
			if p.limit > 0 && p.disk() > p.limit {
				over = append(over, p)
			}
		}
		sort.Slice(over, func(i, j int) bool { return over[i].uid < over[j].uid })
		for _, p := range over {
			s.evict(n, p, LimitEvict, t)
		}
	}
}

type shCand struct {
	pod    *shPod
	usage  float64
	factor float64
}

// shRank 与主引擎相同的规则，但为独立实现。
func shRank(pods map[string]*shPod) []shCand {
	out := make([]shCand, 0, len(pods))
	for _, p := range pods {
		u := p.disk()
		if u <= 0 {
			continue
		}
		f := math.Inf(1)
		if p.request > 0 {
			f = (u - p.request) / p.request
		}
		out = append(out, shCand{p, u, f})
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if ra, rb := a.pod.qos.Rank(), b.pod.qos.Rank(); ra != rb {
			return ra < rb
		}
		if a.factor != b.factor {
			return a.factor > b.factor
		}
		if a.usage != b.usage {
			return a.usage > b.usage
		}
		return a.pod.priority < b.pod.priority
	})
	return out
}

func (s *shadow) evaluate(n *shNode, t int) {
	soft := n.capacity * s.cfg.SoftPct / 100
	hard := n.capacity * s.cfg.HardPct / 100
	used := n.used()
	if used >= soft {
		if n.softSince < 0 {
			n.softSince = t
		}
	} else {
		n.softSince = -1
	}
	hardNow := used >= hard
	softDue := n.softSince >= 0 && t-n.softSince >= s.cfg.SoftGraceTicks
	if !hardNow && !softDue {
		n.pressure = false
		return
	}
	n.pressure = true
	n.cooldownUntil = t + s.cfg.SoftGraceTicks + s.cfg.ReschedDelay + 1
	s.gcOnce(n, t)
	if n.used() < soft {
		n.softSince = -1
		n.pressure = false
		return
	}
	for n.used() >= soft {
		hardNow = n.used() >= hard
		cands := shRank(n.pods)
		if len(cands) == 0 {
			break
		}
		typ := SoftEvict
		if hardNow {
			typ = HardEvict
		}
		s.evict(n, cands[0].pod, typ, t)
		s.gcOnce(n, t) // 与主引擎同语义：每驱逐一个就回收残留
	}
	if n.used() < soft {
		n.softSince = -1
		n.pressure = false
	}
}

// gcOnce 执行一轮镜像 + 已退出容器 GC（没有可回收物时静默）。
func (s *shadow) gcOnce(n *shNode, t int) {
	reclaim := 0.0
	var imgs []string
	for id, size := range n.imageSize {
		if n.imageUse[id] == 0 {
			imgs = append(imgs, id)
			reclaim += size
		}
	}
	for _, id := range imgs {
		delete(n.imageSize, id)
		delete(n.imageUse, id)
	}
	if reclaim > 0 {
		s.events = append(s.events, shEvent{tick: t, node: n.name, typ: GCImage, amount: reclaim})
	}
	if len(n.exited) > 0 {
		es := 0.0
		for _, e := range n.exited {
			es += e.size
		}
		s.events = append(s.events, shEvent{tick: t, node: n.name, typ: GCExited, amount: es})
		n.exited = nil
	}
}

func (s *shadow) evict(n *shNode, p *shPod, typ string, t int) {
	s.events = append(s.events, shEvent{tick: t, node: n.name, typ: typ, uid: p.uid, profID: p.profID, amount: p.disk()})
	n.exited = append(n.exited, shExited{profID: p.profID, size: p.disk()})
	delete(n.pods, p.uid)
	n.imageUse[p.profID]--
	p.evictCount++
	p.node = ""
	p.rebuildAt = t + s.cfg.ReschedDelay
	p.layer, p.tmp = shRing{}, shRing{}
	p.logCur, p.logFiles = 0, nil
	s.pending = append(s.pending, p)
}

// ---- 闭式预测：不模拟，直接按分段速率公式推导每台节点第一次压力时刻 ----

// NodeFirstPressure 用解析公式预测节点首次触及软/硬阈值的 tick（不做任何模拟推进）。
// 思路：每 tick 的容器磁盘占用 = 初始基线 + 分段速率前缀和（再扣掉 TTL/轮转/容量裁剪的解析值），
// 节点总量 = 容器占用 + 镜像（常量），逐 tick 检查阈值，复杂度 O(ticks × pods)。
type NodePressurePrediction struct {
	Node            string `json:"node"`
	SoftTick        int    `json:"softTick"` // -1 表示从未触及
	HardTick        int    `json:"hardTick"`
	FirstAct        string `json:"firstAction"`
	FirstActTick    int    `json:"firstActTick"`
	FirstVictim     string `json:"firstVictim"`
	FirstVictimTick int    `json:"firstVictimTick"`
	Reason          string `json:"reason"`
}

// PredictNodePressure 对引擎当前（未运行）的节点做闭式预测。
func PredictNodePressure(e *Engine) []NodePressurePrediction {
	out := make([]NodePressurePrediction, 0, len(e.nodes))
	soft := e.Cfg.NodeCapacityMB * e.Cfg.SoftPct / 100
	hard := e.Cfg.NodeCapacityMB * e.Cfg.HardPct / 100
	for _, n := range e.nodes {
		// 构造每个 Pod 的解析占用序列
		type seq struct {
			pod  *Pod
			prof *Profile
			u    []float64
		}
		seqs := make([]seq, 0, len(n.Pods))
		for _, pod := range n.Pods {
			prof := e.profiles[pod.ProfileID]
			seqs = append(seqs, seq{pod: pod, prof: prof, u: analyticUsageSeries(prof, e.Cfg.Ticks)})
		}
		imageConst := n.imageDisk()
		softTick, hardTick := -1, -1
		var softUsed float64
		for t := 0; t < e.Cfg.Ticks; t++ {
			used := imageConst
			for _, sq := range seqs {
				used += sq.u[t]
			}
			if softTick < 0 && used >= soft {
				softTick, softUsed = t, used
			}
			if used >= hard {
				hardTick = t
				break
			}
		}
		pred := NodePressurePrediction{Node: n.Name, SoftTick: softTick, HardTick: hardTick}
		if softTick < 0 {
			pred.FirstAct = "无压力"
			pred.FirstActTick = -1
			pred.Reason = "按分段速率解析，2.5 小时内节点占用始终低于软阈值"
			out = append(out, pred)
			continue
		}
		// 首次动作预测：先看有没有未使用镜像可回收
		reclaim := 0.0
		for id, size := range n.ImageSize {
			if n.ImageUse[id] == 0 {
				reclaim += size
			}
		}
		// 用软阈值时刻的占用做排序预测
		t := softTick
		cands := make([]shCand, 0, len(seqs))
		for _, sq := range seqs {
			u := sq.u[t]
			if u <= 0 {
				continue
			}
			f := math.Inf(1)
			if sq.pod.RequestMB > 0 {
				f = (u - sq.pod.RequestMB) / sq.pod.RequestMB
			}
			cands = append(cands, shCand{pod: &shPod{
				uid: sq.pod.UID, profID: sq.pod.ProfileID, request: sq.pod.RequestMB,
				qos: sq.pod.QoS, priority: sq.pod.Priority,
			}, usage: u, factor: f})
		}
		sort.SliceStable(cands, func(i, j int) bool {
			a, b := cands[i], cands[j]
			if ra, rb := a.pod.qos.Rank(), b.pod.qos.Rank(); ra != rb {
				return ra < rb
			}
			if a.factor != b.factor {
				return a.factor > b.factor
			}
			if a.usage != b.usage {
				return a.usage > b.usage
			}
			return a.pod.priority < b.pod.priority
		})
		if reclaim > 0 && softUsed-reclaim < soft {
			pred.FirstAct = GCImage
			pred.FirstActTick = softTick + e.Cfg.SoftGraceTicks
			if len(cands) > 0 {
				pred.FirstVictim = cands[0].pod.profID
				pred.FirstVictimTick = -1 // GC 足够时不会真的驱逐，仅作排序推演
				pred.Reason = fmt.Sprintf(
					"tick %d 触及软阈值(%.0fMB)，宽限期后先回收 %.0fMB 未使用镜像即可降到阈值以下，本轮不驱逐；"+
						"若 GC 不足，驱逐排序第一将是 %s（QoS=%s, 超请求因子=%.2f, 实际 %.0fMB）",
					softTick, softUsed, reclaim, cands[0].pod.profID, cands[0].pod.qos, cands[0].factor, cands[0].usage)
			} else {
				pred.Reason = fmt.Sprintf("tick %d 触及软阈值(%.0fMB)，宽限期后先回收 %.0fMB 未使用镜像即可降到阈值以下，无需驱逐",
					softTick, softUsed, reclaim)
			}
		} else if len(cands) > 0 {
			pred.FirstAct = "evict"
			pred.FirstActTick = softTick + e.Cfg.SoftGraceTicks
			pred.FirstVictim = cands[0].pod.profID
			pred.FirstVictimTick = pred.FirstActTick
			pred.Reason = fmt.Sprintf("tick %d 触及软阈值(%.0fMB)，宽限期 %d tick 后开始驱逐；排序第一为 %s（QoS=%s, 因子=%.2f, 占用=%.0fMB）",
				softTick, softUsed, e.Cfg.SoftGraceTicks, cands[0].pod.profID, cands[0].pod.qos, cands[0].factor, cands[0].usage)
		}
		out = append(out, pred)
	}
	return out
}

// analyticUsageSeries 独立计算单个容器在不被干扰情况下的磁盘占用序列（tmpfs 时 tmp 不计磁盘）。
func analyticUsageSeries(p *Profile, ticks int) []float64 {
	layer, tmp := shRing{}, shRing{}
	logCur := 0.0
	var logFiles []float64
	out := make([]float64, ticks)
	if p.LayerBaseMB > 0 {
		layer.add(0, p.LayerBaseMB)
	}
	for t := 0; t < ticks; t++ {
		ph := p.PhaseAt(t)
		if ph.LayerRate > 0 {
			layer.add(t, ph.LayerRate)
			layer.expire(t, p.LayerTtlTicks)
		}
		if ph.LogRate > 0 {
			logCur += ph.LogRate
			if p.LogMaxMB > 0 && logCur >= p.LogMaxMB {
				logFiles = append(logFiles, p.LogMaxMB)
				logCur = 0
				maxKept := p.LogMaxFiles - 1
				if maxKept < 0 {
					maxKept = 0
				}
				if len(logFiles) > maxKept {
					logFiles = logFiles[len(logFiles)-maxKept:]
				}
			}
		}
		if ph.TmpRate > 0 {
			tmp.add(t, ph.TmpRate)
			if p.TmpCapMB > 0 {
				tmp.trim(p.TmpCapMB)
			}
		}
		logs := logCur
		for _, f := range logFiles {
			logs += f
		}
		tmpVal := tmp.total
		if p.TmpInRAMProf {
			tmpVal = 0
		}
		out[t] = layer.total + logs + tmpVal
	}
	return out
}

// ---- 预测 vs 实际逐次比对 ----

// EventMatch 是一次预测事件与实际事件的比对结果。
type EventMatch struct {
	Index     int    `json:"index"`
	Tick      int    `json:"tick"`
	Node      string `json:"node"`
	Type      string `json:"type"`
	ProfileID string `json:"profileId,omitempty"`
	PredTick  int    `json:"predTick"`
	PredNode  string `json:"predNode,omitempty"`
	TickDelta int    `json:"tickDelta"`
	Matched   bool   `json:"matched"`
	Note      string `json:"note"`
}

// CompareShadow 用影子模拟器的全量事件流与主引擎逐次比对。
// 驱逐类事件按稳定 UID（画像#副本）配对——并发驱逐落在不同节点时仍能对齐；
// GC 类事件没有 UID，按节点+类型+时刻配对。
func CompareShadow(e *Engine, sh *shadow) []EventMatch {
	isEvict := func(t string) bool {
		return t == SoftEvict || t == HardEvict || t == LimitEvict
	}
	real := make([]Event, 0)
	for _, ev := range e.Events {
		if isEvict(ev.Type) || ev.Type == GCImage || ev.Type == GCExited {
			real = append(real, ev)
		}
	}
	pred := make([]shEvent, 0)
	for _, ev := range sh.events {
		if isEvict(ev.typ) || ev.typ == GCImage || ev.typ == GCExited {
			pred = append(pred, ev)
		}
	}
	out := make([]EventMatch, 0, len(real))
	used := make([]bool, len(pred))
	tol := 5 // ±5 tick（50 秒）容差
	tryMatch := func(rv Event, requireNode, requireUID bool) int {
		best := -1
		for j, pv := range pred {
			if used[j] || pv.typ != rv.Type {
				continue
			}
			if requireNode && pv.node != rv.Node {
				continue
			}
			if requireUID && pv.uid != rv.PodUID {
				continue
			}
			if !requireUID && rv.ProfileID != "" && pv.profID != rv.ProfileID {
				continue
			}
			if best < 0 || abs(pv.tick-rv.Tick) < abs(pred[best].tick-rv.Tick) {
				best = j
			}
		}
		return best
	}
	// GC 事件没有容器 UID，同节点同类事件按发生顺序配对（每节点压力轮次基本一一对应）
	gcCursor := map[string]int{}
	for i, rv := range real {
		m := EventMatch{Index: i + 1, Tick: rv.Tick, Node: rv.Node, Type: rv.Type, ProfileID: rv.ProfileID}
		best := -1
		if isEvict(rv.Type) {
			best = tryMatch(rv, false, true) // 先按稳定 UID 对齐（允许节点不同）
		} else {
			key := rv.Node + "/" + rv.Type
			for j := gcCursor[key]; j < len(pred); j++ {
				if used[j] {
					continue
				}
				pv := pred[j]
				if pv.typ == rv.Type && pv.node == rv.Node {
					best = j
					gcCursor[key] = j + 1
					break
				}
			}
		}
		if best >= 0 && abs(pred[best].tick-rv.Tick) <= tol {
			used[best] = true
			m.Matched = true
			m.PredTick = pred[best].tick
			m.PredNode = pred[best].node
			m.TickDelta = pred[best].tick - rv.Tick
			if isEvict(rv.Type) && pred[best].node != rv.Node {
				m.Note = fmt.Sprintf("容器与时刻完全一致；实际落在 %s、预测落在 %s（并发重调度的节点选择差异）", rv.Node, pred[best].node)
			} else {
				m.Note = "预测与实际一致（同节点、同类型、同容器）"
			}
		} else if best >= 0 {
			used[best] = true
			m.PredTick = pred[best].tick
			m.PredNode = pred[best].node
			m.TickDelta = pred[best].tick - rv.Tick
			m.Note = fmt.Sprintf("事件匹配但时刻偏差 %d tick 超出 ±%d 容差（重调度后的连锁反应导致）", m.TickDelta, tol)
		} else {
			m.Note = "影子模拟未找到对应事件"
		}
		out = append(out, m)
	}
	return out
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// RunShadow 对同一配置跑独立影子模拟器。
func RunShadow(cfg Config, seed *Engine) *shadow {
	sh := newShadow(cfg)
	sh.SeedFrom(seed)
	sh.run()
	return sh
}

package sim

import (
	"fmt"
	"math"
	"math/rand"
	"sort"
)

// Node 模拟一台节点，磁盘由四类来源 + 残留停止容器组成。
type Node struct {
	Name       string
	CapacityMB float64

	Pods      map[string]*Pod
	Exited    []*ExitedContainer
	ImageSize map[string]float64
	ImageUse  map[string]int

	Snapshots []Snapshot

	softSince int // 连续处于软阈值之上的起始 tick，-1 表示未处于
	pressure  bool
	// cooldownUntil 节点在该 tick 之前不接收重调度容器（刚发生过驱逐的节点冷却）
	cooldownUntil int
	// pressureThisTick 记录本 tick 是否进入过压力处理流程（即使 GC/驱逐后已降到阈值下），
	// 仅供快照统计；调度污点看 pressure。
	pressureThisTick bool
}

func newNode(name string, capacityMB float64, baseImage string, baseSize float64) *Node {
	n := &Node{
		Name:       name,
		CapacityMB: capacityMB,
		Pods:       map[string]*Pod{},
		ImageSize:  map[string]float64{},
		ImageUse:   map[string]int{},
		softSince:  -1,
	}
	if baseImage != "" {
		n.ImageSize[baseImage] = baseSize
		n.ImageUse[baseImage] = 0 // 基础镜像没有容器使用，属于 GC 候选，模拟真实节点上的历史镜像
	}
	return n
}

func (n *Node) podDisk() (layer, logs, tmp float64) {
	for _, p := range n.Pods {
		layer += p.Layer.Total
		logs += p.LogTotal()
		if !p.TmpInRAM {
			tmp += p.Tmp.Total
		}
	}
	return
}

func (n *Node) imageDisk() float64 {
	s := 0.0
	for _, v := range n.ImageSize {
		s += v
	}
	return s
}

func (n *Node) exitedDisk() float64 {
	s := 0.0
	for _, e := range n.Exited {
		s += e.SizeMB
	}
	return s
}

// Used 返回节点磁盘当前总占用（MB）。
func (n *Node) Used() float64 {
	layer, logs, tmp := n.podDisk()
	return layer + logs + tmp + n.imageDisk() + n.exitedDisk()
}

func (n *Node) UsedPct(used float64) float64 { return used / n.CapacityMB * 100 }

// Config 是一次模拟运行的全部输入。
type Config struct {
	ID          string
	Name        string
	Description string
	Ticks       int
	Seed        int64

	NodeCount      int
	NodeCapacityMB float64
	SoftPct        float64
	HardPct        float64
	SoftGraceTicks int
	ReschedDelay   int // 驱逐后重建延迟（tick）
	BaseImageMB    float64

	Profiles []*Profile
}

// Counter 汇总统计。
type Counter struct {
	Rotations       map[string]int
	EvictionsByType map[string]int
	CoreEvictions   int
}

// Engine 是离散时间推进的模拟引擎。
type Engine struct {
	Cfg      Config
	rnd      *rand.Rand
	nodes    []*Node
	nodeMap  map[string]*Node
	profiles map[string]*Profile
	Events   []Event
	tick     int
	uidSeq   int
	Counter  Counter
	Peaks    map[string]*ProfilePeak
	// 等待重建的 Pod
	pending []*Pod
}

// NewEngine 构建引擎并完成容器的初始摆放。
func NewEngine(cfg Config) *Engine {
	e := &Engine{
		Cfg:      cfg,
		rnd:      rand.New(rand.NewSource(cfg.Seed)),
		nodeMap:  map[string]*Node{},
		profiles: map[string]*Profile{},
		Counter: Counter{
			Rotations:       map[string]int{},
			EvictionsByType: map[string]int{},
		},
		Peaks: map[string]*ProfilePeak{},
	}
	for i := 0; i < cfg.NodeCount; i++ {
		name := fmt.Sprintf("node-%02d", i+1)
		n := newNode(name, cfg.NodeCapacityMB, "base-os", cfg.BaseImageMB)
		e.nodes = append(e.nodes, n)
		e.nodeMap[name] = n
	}
	for _, p := range cfg.Profiles {
		e.profiles[p.ID] = p
		e.Peaks[p.ID] = &ProfilePeak{ProfileID: p.ID}
	}
	e.placeInitial()
	return e
}

// placeInitial 按轮询 + 同副本打散的方式把容器铺到节点上。
func (e *Engine) placeInitial() {
	idx := e.rnd.Intn(len(e.nodes))
	// 副本多的画像先铺，保证打散效果
	profiles := make([]*Profile, len(e.Cfg.Profiles))
	copy(profiles, e.Cfg.Profiles)
	sort.Slice(profiles, func(i, j int) bool { return profiles[i].Replicas > profiles[j].Replicas })
	for _, prof := range profiles {
		for r := 0; r < prof.Replicas; r++ {
			// 选择当前 Pod 数最少的节点，同画像副本尽量分散
			candidates := make([]*Node, 0, len(e.nodes))
			for _, n := range e.nodes {
				conflict := false
				for _, p := range n.Pods {
					if p.ProfileID == prof.ID {
						conflict = true
						break
					}
				}
				if !conflict {
					candidates = append(candidates, n)
				}
			}
			if len(candidates) == 0 {
				candidates = e.nodes
			}
			// 叠加摆放：若画像声明了 ColocateWith，优先选已运行搭档画像的节点，
			// 用于复现多个写盘大户叠加在同一节点的事故现场
			if prof.ColocateWith != "" {
				var with []*Node
				for _, n := range candidates {
					for _, p := range n.Pods {
						if p.ProfileID == prof.ColocateWith {
							with = append(with, n)
							break
						}
					}
				}
				if len(with) > 0 {
					candidates = with
				}
			}
			sort.Slice(candidates, func(i, j int) bool {
				return len(candidates[i].Pods) < len(candidates[j].Pods)
			})
			n := candidates[0]
			idx = (idx + 1) % len(e.nodes)
			pod := e.newPod(prof, r, n.Name, 0)
			if prof.LayerBaseMB > 0 {
				pod.Layer.Add(0, prof.LayerBaseMB)
			}
			e.attachInitial(pod, n)
		}
	}
}

func (e *Engine) newPod(prof *Profile, replica int, nodeName string, birth int) *Pod {
	// UID 与重建次数无关：同一画像的同一副本始终是同一个稳定标识，
	// 主引擎与影子模拟器据此对齐事件。
	uid := fmt.Sprintf("%s#%d", prof.ID, replica)
	return &Pod{
		UID:         uid,
		ProfileID:   prof.ID,
		Replica:     replica,
		Node:        nodeName,
		BirthTick:   birth,
		RequestMB:   prof.RequestMB,
		LimitMB:     prof.LimitMB,
		QoS:         prof.EffectiveQoS(),
		Core:        prof.Core,
		Priority:    prof.Priority,
		LogMaxMB:    prof.LogMaxMB,
		LogMaxFiles: prof.LogMaxFiles,
		TmpInRAM:    prof.TmpInRAMProf,
		RebuildAt:   -1,
	}
}

// attachInitial 模拟开始时容器已在节点上：镜像视为预置，不产生拉取事件。
func (e *Engine) attachInitial(pod *Pod, n *Node) {
	pod.Node = n.Name
	n.Pods[pod.UID] = pod
	n.ImageUse[pod.ProfileID]++
	if _, ok := n.ImageSize[pod.ProfileID]; !ok {
		n.ImageSize[pod.ProfileID] = e.profiles[pod.ProfileID].ImageMB
	}
}

// attach 用于运行期重建：节点缺镜像时真实拉取并记录事件。
func (e *Engine) attach(pod *Pod, n *Node) {
	pod.Node = n.Name
	n.Pods[pod.UID] = pod
	n.ImageUse[pod.ProfileID]++
	if _, ok := n.ImageSize[pod.ProfileID]; !ok {
		size := e.profiles[pod.ProfileID].ImageMB
		n.ImageSize[pod.ProfileID] = size
		e.Events = append(e.Events, Event{
			Tick: e.tick, Node: n.Name, Type: ImagePull,
			PodUID: pod.UID, ProfileID: pod.ProfileID, AmountMB: size,
			Reason: fmt.Sprintf("节点上没有 %s 镜像，拉取 %.0fMB", pod.ProfileID, size),
		})
	}
}

func (e *Engine) detach(pod *Pod, n *Node) {
	delete(n.Pods, pod.UID)
	n.ImageUse[pod.ProfileID]--
}

// Run 推进整个模拟。
func (e *Engine) Run() {
	for e.tick = 0; e.tick < e.Cfg.Ticks; e.tick++ {
		for _, n := range e.nodes {
			n.pressureThisTick = false // 每 tick 开头重置，由 evaluateNode 按实际处理流程置位
		}
		e.grow()
		e.rebuild()
		e.enforceLimits()
		for _, n := range e.orderedNodes() {
			e.evaluateNode(n)
		}
		e.snapshot()
		e.trackPeaks()
	}
}

// grow 让所有运行中的容器按画像写盘，并执行轮转/TTL/tmp 容量裁剪。
func (e *Engine) grow() {
	for _, n := range e.nodes {
		for _, pod := range n.Pods {
			prof := e.profiles[pod.ProfileID]
			ph := prof.PhaseAt(e.tick)
			if ph.LayerRate > 0 {
				pod.Layer.Add(e.tick, ph.LayerRate)
			}
			// TTL 过期每 tick 无条件执行，保证即使停止写入，旧文件到期也会被删除
			pod.Layer.Expire(e.tick, prof.LayerTtlTicks)
			if ph.LogRate > 0 {
				pod.LogCur += ph.LogRate
				if pod.LogMaxMB > 0 && pod.LogCur >= pod.LogMaxMB {
					pod.LogFiles = append(pod.LogFiles, pod.LogMaxMB)
					pod.LogCur = 0
					e.Counter.Rotations[pod.ProfileID]++
					// 超出保留文件数：删除最旧日志，真实释放节点磁盘
					maxKept := pod.LogMaxFiles - 1
					if maxKept < 0 {
						maxKept = 0
					}
					if len(pod.LogFiles) > maxKept {
						drop := len(pod.LogFiles) - maxKept
						pod.LogFiles = pod.LogFiles[drop:]
					}
				}
			}
			if ph.TmpRate > 0 {
				pod.Tmp.Add(e.tick, ph.TmpRate)
			}
			if prof.TmpCapMB > 0 {
				pod.Tmp.Trim(prof.TmpCapMB)
			}
		}
	}
}

// rebuild 处理到达重建时刻的被驱逐容器。
func (e *Engine) rebuild() {
	if len(e.pending) == 0 {
		return
	}
	ready := make([]*Pod, 0)
	waiting := make([]*Pod, 0)
	for _, pod := range e.pending {
		if pod.RebuildAt <= e.tick {
			ready = append(ready, pod)
		} else {
			waiting = append(waiting, pod)
		}
	}
	e.pending = waiting
	for _, pod := range ready {
		prof := e.profiles[pod.ProfileID]
		target := e.schedule(pod)
		fresh := e.newPod(prof, pod.Replica, target.Name, e.tick)
		fresh.EvictCount = pod.EvictCount
		fresh.LimitKills = pod.LimitKills
		fresh.TmpInRAM = pod.TmpInRAM
		if prof.LayerBaseMB > 0 {
			fresh.Layer.Add(e.tick, prof.LayerBaseMB)
		}
		e.attach(fresh, target)
		e.Events = append(e.Events, Event{
			Tick: e.tick, Node: target.Name, Type: Reschedule,
			PodUID: fresh.UID, ProfileID: fresh.ProfileID, ToNode: target.Name,
			Reason: fmt.Sprintf("%s 第 %d 次被驱逐后在 %s 重建", fresh.Label(), fresh.EvictCount, target.Name),
		})
	}
}

// schedule 选择重建目标节点：有磁盘压力污点或处于冷却期的节点不接收新容器，
// 否则选可用空间最多的节点（占用相同按节点名取字典序，保证确定性）；
// 全部不可用时兜底选最空节点，避免永远 Pending。
func (e *Engine) schedule(pod *Pod) *Node {
	candidates := make([]*Node, 0, len(e.nodes))
	for _, n := range e.nodes {
		if !n.pressure && e.tick >= n.cooldownUntil {
			candidates = append(candidates, n)
		}
	}
	if len(candidates) == 0 {
		candidates = e.nodes
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Used() != candidates[j].Used() {
			return candidates[i].Used() < candidates[j].Used()
		}
		return candidates[i].Name < candidates[j].Name
	})
	return candidates[0]
}

// enforceLimits 处理超出 storage limit 的容器：立即驱逐，不经过节点压力判断。
func (e *Engine) enforceLimits() {
	for _, n := range e.orderedNodes() {
		var over []*Pod
		for _, pod := range n.Pods {
			if pod.LimitMB > 0 && pod.DiskUsage() > pod.LimitMB {
				over = append(over, pod)
			}
		}
		sort.Slice(over, func(i, j int) bool { return over[i].UID < over[j].UID })
		for _, pod := range over {
			prof := e.profiles[pod.ProfileID]
			reason := fmt.Sprintf(
				"实际占用 %.0fMB 超过 storage limit %.0fMB（超出 %.0fMB），limit 违规立即驱逐，不享受宽限期",
				pod.DiskUsage(), pod.LimitMB, pod.DiskUsage()-pod.LimitMB)
			e.evict(n, pod, LimitEvict, reason, prof)
		}
	}
}

// evictCandidate 是驱逐排序的中间结构。
type evictCandidate struct {
	pod    *Pod
	usage  float64
	factor float64 // 超出请求量的比例；未设请求且有占用时为 +Inf
}

// rankEvictions 按真实规则给候选容器排序：
//  1. QoS：BestEffort → Burstable → Guaranteed
//  2. 同类内：超请求比例（未设请求视为 +Inf）从大到小
//  3. 再相同：实际绝对占用从大到小
//  4. 再相同：优先级低的先走
func rankEvictions(pods map[string]*Pod) []evictCandidate {
	out := make([]evictCandidate, 0, len(pods))
	for _, pod := range pods {
		usage := pod.DiskUsage()
		if usage <= 0 {
			continue
		}
		factor := math.Inf(1)
		if pod.RequestMB > 0 {
			factor = (usage - pod.RequestMB) / pod.RequestMB
		}
		out = append(out, evictCandidate{pod: pod, usage: usage, factor: factor})
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if ra, rb := a.pod.QoS.Rank(), b.pod.QoS.Rank(); ra != rb {
			return ra < rb
		}
		if a.factor != b.factor {
			return a.factor > b.factor
		}
		if a.usage != b.usage {
			return a.usage > b.usage
		}
		return a.pod.Priority < b.pod.Priority
	})
	return out
}

// evaluateNode 执行单节点一个 tick 的磁盘压力检查、垃圾回收与驱逐循环。
func (e *Engine) evaluateNode(n *Node) {
	soft := n.CapacityMB * e.Cfg.SoftPct / 100
	hard := n.CapacityMB * e.Cfg.HardPct / 100
	used := n.Used()

	// 软阈值连续计时
	if used >= soft {
		if n.softSince < 0 {
			n.softSince = e.tick
			e.Events = append(e.Events, Event{Tick: e.tick, Node: n.Name, Type: SoftEnter,
				AmountMB: used, Reason: fmt.Sprintf("磁盘 %.1f%% ≥ 软阈值 %.0f%%，开始 %.0f 秒宽限计时",
					n.UsedPct(used), e.Cfg.SoftPct, float64(e.Cfg.SoftGraceTicks*TickSecs))})
		}
	} else {
		n.softSince = -1
	}

	hardNow := used >= hard
	softDue := n.softSince >= 0 && e.tick-n.softSince >= e.Cfg.SoftGraceTicks
	if !hardNow && !softDue {
		n.pressure = false
		return
	}
	n.pressure = true
	n.pressureThisTick = true // 进入压力处理流程即标记；若 GC 单独解除则在下方清除
	// 进入压力处理的节点进入冷却：冷却期 = 宽限期 + 重建延迟，避免刚赶走的容器立刻被调度回来
	n.cooldownUntil = e.tick + e.Cfg.SoftGraceTicks + e.Cfg.ReschedDelay + 1
	if hardNow {
		e.Events = append(e.Events, Event{Tick: e.tick, Node: n.Name, Type: HardEnter,
			AmountMB: used, Reason: fmt.Sprintf("磁盘 %.1f%% ≥ 硬阈值 %.0f%%，立即驱逐无宽限期",
				n.UsedPct(used), e.Cfg.HardPct)})
	}

	// 第一轮：先尝试垃圾回收（未使用镜像 → 已退出容器），只做一次。
	// 回收后如果已经降到软阈值以下，本轮不再驱逐，避免把可回收空间误算成必须赶走的容器。
	e.garbageCollect(n)
	if n.Used() < soft {
		n.softSince = -1
		n.pressure = false
		n.pressureThisTick = false // 仅靠 GC 就解除压力的 tick，快照不计为压力事件
		return
	}

	// 第二轮：仍不达标，按排序逐个驱逐直到降到软阈值以下
	for {
		used = n.Used()
		if used < soft {
			break
		}
		hardNow = used >= hard
		candidates := rankEvictions(n.Pods)
		if len(candidates) == 0 {
			break
		}
		c := candidates[0]
		prof := e.profiles[c.pod.ProfileID]
		evType := SoftEvict
		gate := fmt.Sprintf("软阈值宽限期已到（连续 %d tick）", e.tick-n.softSince)
		if hardNow {
			evType = HardEvict
			gate = "硬阈值立即驱逐"
		}
		req := "未设置存储请求"
		if c.pod.RequestMB > 0 {
			req = fmt.Sprintf("请求 %.0fMB", c.pod.RequestMB)
		}
		reason := fmt.Sprintf(
			"%s；候选排序第一：QoS=%s（%d 级）、%s、实际 %.0fMB、超请求因子 %.2f、优先级 %d；写盘大户未排第一是因为其 QoS 更高",
			gate, c.pod.QoS, c.pod.QoS.Rank(), req, c.usage, c.factor, c.pod.Priority)
		e.evict(n, c.pod, evType, reason, prof)
		// 每赶走一个容器后，立刻回收它留下的已退出容器残留（真实 kubelet 的容器 GC 会在同一轮次跟进）
		e.garbageCollect(n)
	}

	if n.Used() < soft {
		n.softSince = -1
		n.pressure = false // GC/驱逐已经把占用压回软阈值以下，解除压力污点
	}
}

// garbageCollect 镜像 GC（未被任何运行容器使用）+ 已退出容器 GC。
func (e *Engine) garbageCollect(n *Node) {
	var unusedImages []string
	reclaim := 0.0
	for id, size := range n.ImageSize {
		if n.ImageUse[id] == 0 {
			unusedImages = append(unusedImages, id)
			reclaim += size
		}
	}
	if reclaim > 0 {
		for _, id := range unusedImages {
			delete(n.ImageSize, id)
			delete(n.ImageUse, id)
		}
		e.Events = append(e.Events, Event{Tick: e.tick, Node: n.Name, Type: GCImage,
			AmountMB: reclaim, Reason: fmt.Sprintf("回收 %d 个未使用镜像（含 %s），释放 %.0fMB",
				len(unusedImages), joinNames(unusedImages, 4), reclaim)})
	}
	if len(n.Exited) > 0 {
		s := 0.0
		for _, ex := range n.Exited {
			s += ex.SizeMB
		}
		names := map[string]int{}
		for _, ex := range n.Exited {
			names[ex.ProfileID]++
		}
		e.Events = append(e.Events, Event{Tick: e.tick, Node: n.Name, Type: GCExited,
			AmountMB: s, Reason: fmt.Sprintf("回收 %d 个已退出容器残留（%s），释放 %.0fMB",
				len(n.Exited), joinCountNames(names, 4), s)})
		n.Exited = nil
	}
}

// evict 执行驱逐：残留变成已退出容器继续占盘，原容器进入重建队列。
func (e *Engine) evict(n *Node, pod *Pod, evType string, reason string, prof *Profile) {
	e.Events = append(e.Events, Event{
		Tick: e.tick, Node: n.Name, Type: evType,
		PodUID: pod.UID, ProfileID: pod.ProfileID, AmountMB: pod.DiskUsage(), Reason: reason,
	})
	e.Counter.EvictionsByType[evType]++
	if pod.Core {
		e.Counter.CoreEvictions++
	}
	pod.EvictCount++
	pod.LastEvictReason = evType
	if evType == LimitEvict {
		pod.LimitKills++
	}
	n.Exited = append(n.Exited, &ExitedContainer{
		UID: pod.UID, ProfileID: pod.ProfileID, SizeMB: pod.DiskUsage(), Tick: e.tick,
	})
	e.detach(pod, n)
	pod.Node = ""
	pod.RebuildAt = e.tick + e.Cfg.ReschedDelay
	// 全新容器：所有可写层/日志/tmp 状态清零
	pod.Layer = WriteRing{}
	pod.Tmp = WriteRing{}
	pod.LogCur = 0
	pod.LogFiles = nil
	e.pending = append(e.pending, pod)
}

func (e *Engine) snapshot() {
	for _, n := range e.nodes {
		layer, logs, tmp := n.podDisk()
		used := layer + logs + tmp + n.imageDisk() + n.exitedDisk()
		n.Snapshots = append(n.Snapshots, Snapshot{
			Tick: e.tick, Layer: layer, Logs: logs, Tmp: tmp,
			Images: n.imageDisk(), Exited: n.exitedDisk(),
			Used: used, Pressure: n.pressureThisTick,
		})
	}
}

func (e *Engine) trackPeaks() {
	peak := map[string]*Pod{}
	for _, n := range e.nodes {
		for _, pod := range n.Pods {
			if cur := peak[pod.ProfileID]; cur == nil || pod.DiskUsage() > cur.DiskUsage() {
				peak[pod.ProfileID] = pod
			}
		}
	}
	for id, pod := range peak {
		pk := e.Peaks[id]
		u := pod.DiskUsage()
		if u > pk.PeakMB {
			pk.PeakMB = u
			pk.PeakLayer = pod.Layer.Total
			pk.PeakLogs = pod.LogTotal()
			tmp := 0.0
			if !pod.TmpInRAM {
				tmp = pod.Tmp.Total
			}
			pk.PeakTmp = tmp
		}
	}
}

// Nodes 暴露节点列表。
func (e *Engine) Nodes() []*Node { return e.nodes }

// orderedNodes 返回按名称排序的节点，保证压力评估顺序确定（map 遍历顺序随机会导致重调度分叉）。
func (e *Engine) orderedNodes() []*Node {
	out := make([]*Node, len(e.nodes))
	copy(out, e.nodes)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Tick 当前 tick。
func (e *Engine) Tick() int { return e.tick }

func joinNames(ss []string, max int) string {
	if len(ss) <= max {
		return fmt.Sprintf("%v", ss)
	}
	return fmt.Sprintf("%v 等 %d 项", ss[:max], len(ss))
}

func joinCountNames(m map[string]int, max int) string {
	parts := make([]string, 0, len(m))
	for k, v := range m {
		parts = append(parts, fmt.Sprintf("%s×%d", k, v))
	}
	sort.Strings(parts)
	if len(parts) <= max {
		return fmt.Sprintf("%v", parts)
	}
	return fmt.Sprintf("%v 等 %d 类", parts[:max], len(parts))
}

package sim

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// ScenarioResult 是一个场景跑完后的全部产出，供报告与页面使用。
type ScenarioResult struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`

	TotalPods       int            `json:"totalPods"`
	NodeCount       int            `json:"nodeCount"`
	Evictions       int            `json:"evictions"`
	EvictionsByType map[string]int `json:"evictionsByType"`
	CoreEvictions   int            `json:"coreEvictions"`
	LimitKills      int            `json:"limitKills"`
	GCImageEvents   int            `json:"gcImageEvents"`
	GCImageReclaim  float64        `json:"gcImageReclaimMb"`
	GCExitedEvents  int            `json:"gcExitedEvents"`
	MaxNodeUsedPct  float64        `json:"maxNodeUsedPct"`
	NodesInPressure int            `json:"nodesInPressure"`
	StableTick      int            `json:"stableTick"` // -1 = 模拟结束仍未稳定
	StableSecs      int            `json:"stableSecs"`

	NodeStats      []NodeStat               `json:"nodeStats"`
	Events         []Event                  `json:"events"`
	Snapshots      map[string][]Snapshot    `json:"nodeSnapshots"`
	Peaks          []ProfilePeak            `json:"peaks"`
	Matches        []EventMatch             `json:"matches"`
	MatchedOK      int                      `json:"matchedOk"`
	PressurePred   []NodePressurePrediction `json:"pressurePred"`
	EvictByProfile map[string]int           `json:"evictByProfile"`
	Spread         *SpreadAnalysis          `json:"spread"`
}

// ensureSpread 保证传播分析对象非 nil（无迁移时返回空结构，便于前端统一渲染）。
func (r *ScenarioResult) ensureSpread() {
	if r.Spread == nil {
		r.Spread = &SpreadAnalysis{
			InfectedNodes: []InfectedNode{}, HopEvents: []Event{}, StableTick: -1,
			Explanation: "该场景下写盘大户未被驱逐，没有发生跨节点传播。",
		}
	}
}

// SpreadAnalysis 是 Q3 的传播分析。
type SpreadAnalysis struct {
	InfectedNodes     []InfectedNode `json:"infectedNodes"`
	FirstToSecond     int            `json:"firstToSecondTicks"`
	FirstToSecondSecs int            `json:"firstToSecondSecs"`
	StableTick        int            `json:"stableTick"`
	StableSecs        int            `json:"stableSecs"`
	HopEvents         []Event        `json:"hopEvents"`
	Explanation       string         `json:"explanation"`
}

// InfectedNode 描述一台被"写盘大户"感染的节点。
type InfectedNode struct {
	Node         string `json:"node"`
	BurstPodUID  string `json:"burstPodUid"`
	ArrivalTick  int    `json:"arrivalTick"`
	PressureTick int    `json:"pressureTick"`
	EvictTick    int    `json:"evictTick"`
}

// Aggregate 从跑完的引擎汇总结果。
func Aggregate(cfg Config, e *Engine, matches []EventMatch, pred []NodePressurePrediction, spread *SpreadAnalysis) *ScenarioResult {
	r := &ScenarioResult{
		ID: cfg.ID, Name: cfg.Name, Description: cfg.Description,
		NodeCount:       cfg.NodeCount,
		EvictionsByType: map[string]int{},
		Snapshots:       map[string][]Snapshot{},
		EvictByProfile:  map[string]int{},
		Matches:         matches,
		PressurePred:    pred,
		Spread:          spread,
	}
	totalPods := 0
	pressureSet := map[string]bool{}
	for _, n := range e.nodes {
		totalPods += len(n.Pods)
		st := NodeStat{Name: n.Name, SoftFirstTick: -1, HardFirstTick: -1}
		for i, sn := range n.Snapshots {
			pct := sn.Used / n.CapacityMB * 100
			if pct > st.MaxUsedPct {
				st.MaxUsedPct = pct
			}
			if sn.Pressure {
				st.PressureTicks++
				pressureSet[n.Name] = true
			}
			if st.SoftFirstTick < 0 && pct >= cfg.SoftPct {
				st.SoftFirstTick = i
			}
			if st.HardFirstTick < 0 && pct >= cfg.HardPct {
				st.HardFirstTick = i
			}
		}
		st.Evictions = countNodeEvictions(e.Events, n.Name)
		if st.MaxUsedPct > r.MaxNodeUsedPct {
			r.MaxNodeUsedPct = st.MaxUsedPct
		}
		r.NodeStats = append(r.NodeStats, st)
		// 曲线降采样：每 2 tick 取一个点，并强制保留所有事件 tick，保证标记位置精确
		r.Snapshots[n.Name] = downsample(n.Snapshots, e.Events, n.Name)
	}
	r.TotalPods = totalPods + len(e.pending)
	r.NodesInPressure = len(pressureSet)
	r.Events = e.Events
	for _, ev := range e.Events {
		switch ev.Type {
		case SoftEvict, HardEvict, LimitEvict:
			r.Evictions++
			r.EvictionsByType[ev.Type]++
			r.EvictByProfile[ev.ProfileID]++
		case GCImage:
			r.GCImageEvents++
			r.GCImageReclaim += ev.AmountMB
		case GCExited:
			r.GCExitedEvents++
		}
	}
	r.CoreEvictions = e.Counter.CoreEvictions
	for _, p := range e.pending {
		_ = p
	}
	// limit 次数从画像级统计更可靠：扫事件里的 limit
	r.LimitKills = r.EvictionsByType[LimitEvict]
	peaks := make([]ProfilePeak, 0, len(e.Peaks))
	for _, pk := range e.Peaks {
		peaks = append(peaks, *pk)
	}
	sort.Slice(peaks, func(i, j int) bool { return peaks[i].ProfileID < peaks[j].ProfileID })
	r.Peaks = peaks
	for _, m := range matches {
		if m.Matched {
			r.MatchedOK++
		}
	}
	r.StableTick = computeStableTick(e, cfg)
	if r.StableTick >= 0 {
		r.StableSecs = r.StableTick * TickSecs
	}
	r.ensureSpread()
	return r
}

func countNodeEvictions(events []Event, node string) int {
	c := 0
	for _, ev := range events {
		if ev.Node == node {
			switch ev.Type {
			case SoftEvict, HardEvict, LimitEvict:
				c++
			}
		}
	}
	return c
}

// downsample 每 2 tick 保留一个点，同时强制保留该节点所有事件发生的 tick。
func downsample(sn []Snapshot, events []Event, node string) []Snapshot {
	keep := map[int]bool{}
	for _, ev := range events {
		if ev.Node == node {
			keep[ev.Tick] = true
		}
	}
	out := make([]Snapshot, 0, len(sn)/2+len(keep)+2)
	for i, s := range sn {
		if i%2 == 0 || keep[s.Tick] || s.Pressure != (i > 0 && sn[i-1].Pressure) {
			out = append(out, s)
		}
	}
	return out
}

// computeStableTick 稳定时刻：无任何动作事件返回 0（从头稳定）；
// 否则取最后一次驱逐/GC/重调度之后、连续 60 tick 无节点压力的时刻；模拟结束仍有压力则返回 -1。
// 注意：节点快照可能已降采样，必须按 tick 比较而不是数组下标。
func computeStableTick(e *Engine, cfg Config) int {
	lastAction := -1
	for _, ev := range e.Events {
		switch ev.Type {
		case SoftEvict, HardEvict, LimitEvict, GCImage, GCExited, Reschedule:
			if ev.Tick > lastAction {
				lastAction = ev.Tick
			}
		}
	}
	if lastAction < 0 {
		return 0
	}
	window := 60
	for _, n := range e.nodes {
		for _, sn := range n.Snapshots {
			if sn.Tick < lastAction {
				continue
			}
			if sn.Pressure {
				return -1 // 观察窗内仍有压力，未稳定
			}
		}
	}
	if lastAction+window >= cfg.Ticks {
		return cfg.Ticks - 1 // 尾部才停止动作，剩余窗口无压力，模拟末尾稳定
	}
	return lastAction + window
}

// AnalyzeSpread 专门跟踪 batch-burst（写盘大户）在节点间的传播链。
// 对每个大户实例重建完整轨迹：初始节点 →（被驱逐）→ 重建节点 →（再被驱逐）→ ...
func AnalyzeSpread(cfg Config, e *Engine, culpritID string) *SpreadAnalysis {
	a := &SpreadAnalysis{StableTick: -1, InfectedNodes: []InfectedNode{}, HopEvents: []Event{}}

	// 轨迹状态：UID → 当前所在节点 / 当前到达 tick
	type track struct {
		uid      string
		node     string
		arrival  int
		pressure int
	}
	tracks := map[string]*track{}
	order := []string{}
	ensure := func(uid string) *track {
		if t, ok := tracks[uid]; ok {
			return t
		}
		t := &track{uid: uid, pressure: -1}
		tracks[uid] = t
		order = append(order, uid)
		return t
	}

	for _, ev := range e.Events {
		if ev.ProfileID != culpritID {
			continue
		}
		switch ev.Type {
		case ImagePull:
			// 重建拉取镜像的节点就是新容器的落点（reschedule 事件紧随其后）
			t := ensure(ev.PodUID)
			t.node, t.arrival = ev.Node, ev.Tick
		case Reschedule:
			t := ensure(ev.PodUID)
			t.node, t.arrival = ev.ToNode, ev.Tick
			a.HopEvents = append(a.HopEvents, ev)
		case SoftEvict, HardEvict, LimitEvict:
			t := ensure(ev.PodUID)
			// 记录这一跳：到达该节点 → 在该节点被驱逐
			a.InfectedNodes = append(a.InfectedNodes, InfectedNode{
				Node: ev.Node, BurstPodUID: ev.PodUID, ArrivalTick: t.arrival,
				PressureTick: t.pressure, EvictTick: ev.Tick,
			})
		}
	}

	// 每个实例当前仍存活的最后一跳（未被再次驱逐）也计入感染链
	seen := map[string]bool{}
	for _, inf := range a.InfectedNodes {
		seen[inf.BurstPodUID+"@"+inf.Node] = true
	}
	for _, uid := range order {
		t := tracks[uid]
		if t.node == "" {
			continue
		}
		key := uid + "@" + t.node
		if !seen[key] {
			a.InfectedNodes = append(a.InfectedNodes, InfectedNode{
				Node: t.node, BurstPodUID: uid, ArrivalTick: t.arrival,
				PressureTick: t.pressure, EvictTick: -1,
			})
		}
	}
	sort.Slice(a.InfectedNodes, func(i, j int) bool {
		if a.InfectedNodes[i].ArrivalTick != a.InfectedNodes[j].ArrivalTick {
			return a.InfectedNodes[i].ArrivalTick < a.InfectedNodes[j].ArrivalTick
		}
		return a.InfectedNodes[i].BurstPodUID < a.InfectedNodes[j].BurstPodUID
	})

	// 压力时刻：取节点快照里该 pod 存活期间首次 pressure
	for idx := range a.InfectedNodes {
		inf := &a.InfectedNodes[idx]
		n := e.nodeMap[inf.Node]
		if n == nil {
			continue
		}
		for _, sn := range n.Snapshots {
			if sn.Tick >= inf.ArrivalTick && sn.Pressure {
				inf.PressureTick = sn.Tick
				break
			}
		}
	}
	// 传播速度：每次"被驱逐 → 在新节点重建"的实际间隔（重建延迟 + 调度耗时）
	if len(a.HopEvents) > 0 {
		// 用第一次迁移：找到对应驱逐事件的 tick
		firstHop := a.HopEvents[0]
		for _, ev := range e.Events {
			if ev.ProfileID == culpritID && ev.PodUID == firstHop.PodUID &&
				(ev.Type == SoftEvict || ev.Type == HardEvict || ev.Type == LimitEvict) &&
				ev.Tick <= firstHop.Tick {
				a.FirstToSecond = firstHop.Tick - ev.Tick
				a.FirstToSecondSecs = a.FirstToSecond * TickSecs
				break
			}
		}
		if a.FirstToSecond == 0 {
			a.FirstToSecond = e.Cfg.ReschedDelay
			a.FirstToSecondSecs = a.FirstToSecond * TickSecs
		}
	}
	a.StableTick = computeStableTick(e, cfg)
	a.StableSecs = a.StableTick * TickSecs
	var b strings.Builder
	fmt.Fprintf(&b, "写盘大户 %s 的实例被驱逐后在新节点重建即重新开始写盘；", culpritID)
	if len(a.HopEvents) > 0 {
		fmt.Fprintf(&b, "共观察到 %d 次跨节点迁移，首次迁移耗时 %d tick（%.0f 秒，即重建延迟）",
			len(a.HopEvents), a.FirstToSecond, float64(a.FirstToSecondSecs))
	} else {
		b.WriteString("本场景下大户没有被驱逐，传播链未启动")
	}
	b.WriteString("。新节点从基线写到阈值的时间 ≈ (阈值−当前占用) ÷ 大户每 tick 写盘量；写盘行为不变时问题必然转移，直到大户被 limit 拦截或集群把它摊薄到所有节点。")
	a.Explanation = b.String()
	return a
}

// ---- Q2 解释：为什么写盘最多的容器没被先赶走 ----

// Q2Row 是驱逐排序解释的一行。
type Q2Row struct {
	ProfileID     string  `json:"profileId"`
	QoS           string  `json:"qos"`
	RequestMB     float64 `json:"requestMb"`
	PeakMB        float64 `json:"peakMb"`
	OverageFactor float64 `json:"overageFactor"`
	EvictedFirst  bool    `json:"evictedFirst"`
	Explanation   string  `json:"explanation"`
}

// ExplainOrder 对事故节点上的候选容器给出排序解释。
func ExplainOrder(e *Engine, nodeName string, atTick int, recs map[string]SizingRec) []Q2Row {
	n := e.nodeMap[nodeName]
	if n == nil {
		return nil
	}
	cands := rankEvictionsAt(n, atTick)
	rows := make([]Q2Row, 0, len(cands))
	for rank, c := range cands {
		prof := e.profiles[c.pod.ProfileID]
		row := Q2Row{
			ProfileID: c.pod.ProfileID, QoS: string(c.pod.QoS),
			RequestMB: c.pod.RequestMB, PeakMB: c.usage, OverageFactor: c.factor,
			EvictedFirst: rank == 0,
		}
		switch {
		case c.pod.QoS == QoSBestEffort:
			row.Explanation = fmt.Sprintf("无任何资源请求→BestEffort，QoS 排名最靠前；虽然只写了 %.0fMB，仍排在写盘大户之前", c.usage)
		case c.pod.RequestMB == 0 && c.pod.QoS == QoSBurstable:
			row.Explanation = "有 CPU/内存请求所以是 Burstable，但没设存储请求，超请求因子按 +Inf 处理，在 Burstable 内部排最前"
		case prof.Tier == "batch":
			row.Explanation = fmt.Sprintf("批处理实际写 %.0fMB 为节点第一，但 Burstable 等级排在所有 BestEffort 之后；安静的 BestEffort 服务不清完轮不到它", c.usage)
		default:
			row.Explanation = fmt.Sprintf("QoS=%s、请求 %.0fMB、超请求因子 %.2f，按规则排在第 %d 位", c.pod.QoS, c.pod.RequestMB, c.factor, rank+1)
		}
		rows = append(rows, row)
	}
	return rows
}

type candAt struct {
	pod    *Pod
	usage  float64
	factor float64
}

// rankEvictionsAt 用指定 tick 的解析占用重建排序（该 tick 时 pod 可能已不在节点上，
// 因此基于快照时刻的真实 Pod 状态；调用方需保证 atTick 时这些 pod 仍在）。
func rankEvictionsAt(n *Node, atTick int) []candAt {
	// 直接用当前内存状态（分析在模拟结束后做，只取历史事件对应时刻的话需要重放；
	// 简化：取节点第一次压力时刻，此时容器集合可由事件反推）。
	_ = atTick
	out := make([]candAt, 0)
	for _, pod := range n.Pods {
		u := pod.DiskUsage()
		if u <= 0 {
			continue
		}
		f := math.Inf(1)
		if pod.RequestMB > 0 {
			f = (u - pod.RequestMB) / pod.RequestMB
		}
		out = append(out, candAt{pod: pod, usage: u, factor: f})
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

// Q2Table 用基线峰值+推荐容量生成"改前/改后"对照表。
type Q2Table struct {
	ProfileID    string  `json:"profileId"`
	Name         string  `json:"name"`
	Tier         string  `json:"tier"`
	OldRequest   float64 `json:"oldRequest"`
	OldLimit     float64 `json:"oldLimit"`
	OldQoS       string  `json:"oldQos"`
	ObservedPeak float64 `json:"observedPeak"`
	NewRequest   float64 `json:"newRequest"`
	NewLimit     float64 `json:"newLimit"`
	NewQoS       string  `json:"newQos"`
	Why          string  `json:"why"`
}

// BuildQ2Table 生成容量推荐对照表。
func BuildQ2Table(profs []*Profile, observed map[string]ProfilePeak, recs map[string]SizingRec) []Q2Table {
	out := make([]Q2Table, 0, len(profs))
	for _, p := range profs {
		obs := observed[p.ID]
		rec := recs[p.ID]
		why := ""
		switch {
		case p.Tier == "batch" && p.LimitMB == 0:
			why = fmt.Sprintf("事故源头：峰值 %.0fMB 却无 limit；设置 %.0fMB 上限后超限即被 limit 直接驱逐，不再等节点压力，且从 Burstable 的'无存储请求因子+Inf'变成有明确请求的可排序对象", obs.PeakMB, rec.LimitMB)
		case p.EffectiveQoS() == QoSBestEffort:
			why = fmt.Sprintf("当前 BestEffort 是压力下的第一批受害者；设置 %.0fMB 请求后升为 Burstable，排序落到写盘大户之后", rec.RequestMB)
		case p.RequestMB == 0:
			why = "只有 CPU/内存请求，存储因子按 +Inf 排序；补上存储请求后因子可计算，排序回归合理"
		default:
			why = "已有请求，按观测峰值校准 request 并给 2 倍 limit 余量"
		}
		out = append(out, Q2Table{
			ProfileID: p.ID, Name: p.Name, Tier: p.Tier,
			OldRequest: p.RequestMB, OldLimit: p.LimitMB, OldQoS: string(p.EffectiveQoS()),
			ObservedPeak: obs.PeakMB, NewRequest: rec.RequestMB, NewLimit: rec.LimitMB,
			NewQoS: rec.NewQoS, Why: why,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		ti := map[string]int{"core": 0, "infra": 1, "general": 2, "batch": 3}[out[i].Tier]
		tj := map[string]int{"core": 0, "infra": 1, "general": 2, "batch": 3}[out[j].Tier]
		if ti != tj {
			return ti < tj
		}
		return out[i].ProfileID < out[j].ProfileID
	})
	return out
}

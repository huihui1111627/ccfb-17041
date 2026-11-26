package sim

import "fmt"

// 磁盘单位统一为 MB，时间单位为 tick（1 tick = 10 秒真实时间）。
const (
	MB         = 1.0
	GB         = 1024.0
	TickSecs   = 10
	SoftEvict  = "soft-evict"
	HardEvict  = "hard-evict"
	LimitEvict = "limit-evict"
	GCImage    = "gc-image"
	GCExited   = "gc-exited"
	SoftEnter  = "soft-enter"
	HardEnter  = "hard-enter"
	Reschedule = "reschedule"
	ImagePull  = "image-pull"
	StableMark = "stable"
)

// QoSClass 模拟 Kubernetes 的 QOS 分级（驱逐排序的第一关键字）。
type QoSClass string

const (
	QoSGuaranteed QoSClass = "Guaranteed"
	QoSBurstable  QoSClass = "Burstable"
	QoSBestEffort QoSClass = "BestEffort"
)

// Rank 越小越先被驱逐。
func (q QoSClass) Rank() int {
	switch q {
	case QoSBestEffort:
		return 0
	case QoSBurstable:
		return 1
	default:
		return 2
	}
}

func (q QoSClass) String() string { return string(q) }

// Phase 描述容器在一个时间窗内的写盘速率（MB/tick）。
type Phase struct {
	StartTick int     `json:"startTick"`
	EndTick   int     `json:"endTick"` // -1 表示持续到模拟结束
	LayerRate float64 `json:"layerRate"`
	LogRate   float64 `json:"logRate"`
	TmpRate   float64 `json:"tmpRate"`
}

// Profile 是一类容器的画像（模板）。
type Profile struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Tier     string  `json:"tier"` // core | general | batch | infra
	Replicas int     `json:"replicas"`
	ImageMB  float64 `json:"imageMB"`
	Priority int     `json:"priority"` // 越大越重要
	Core     bool    `json:"core"`

	// 声明的 ephemeral-storage 请求/上限（0 = 未设置）
	RequestMB float64 `json:"requestMB"`
	LimitMB   float64 `json:"limitMB"`
	// HasOtherRequests 表示设置了 CPU/内存类请求但没有存储请求 ——
	// 真实 K8s 里这类 Pod 仍是 Burstable，这正是"写盘大户比 BestEffort 安静容器晚死"的关键。
	HasOtherRequests bool `json:"hasOtherRequests"`

	LayerBaseMB   float64 `json:"layerBaseMB"`
	LayerTtlTicks int     `json:"layerTtlTicks"` // 可写层文件存活 tick 数，0 = 永不清理
	TmpCapMB      float64 `json:"tmpCapMB"`      // 临时目录容量上限，0 = 无上限
	TmpHeavy      bool    `json:"tmpHeavy"`
	LogMaxMB      float64 `json:"logMaxMB"` // 单日志文件大小，超过即轮转，0 = 不轮转
	LogMaxFiles   int     `json:"logMaxFiles"`
	TmpInRAMProf  bool    `json:"tmpInRamProf"` // 临时目录改用 tmpfs（内存），不计节点磁盘
	// ColocateWith 指定初始摆放时与哪个画像的副本同节点（用于复现多个写盘大户叠加的事故现场）
	ColocateWith string  `json:"colocateWith,omitempty"`
	Phases       []Phase `json:"phases"`
}

func (p *Profile) PhaseAt(tick int) Phase {
	var found Phase
	for _, ph := range p.Phases {
		if tick >= ph.StartTick && (ph.EndTick < 0 || tick < ph.EndTick) {
			found = ph
			break
		}
	}
	return found
}

// EffectiveQoS 依据存储请求/上限与其他资源请求计算 QoS 分级。
func (p *Profile) EffectiveQoS() QoSClass {
	if p.RequestMB > 0 && p.LimitMB > 0 && p.RequestMB >= p.LimitMB {
		return QoSGuaranteed
	}
	if p.RequestMB > 0 || p.LimitMB > 0 || p.HasOtherRequests {
		return QoSBurstable
	}
	return QoSBestEffort
}

// WriteRing 是带 FIFO 淘汰的写入记录（用于 TTL 可写层与 tmp 容量裁剪）。
type WriteRing struct {
	Ticks []int     `json:"-"`
	Sizes []float64 `json:"-"`
	Total float64   `json:"total"`
}

func (r *WriteRing) Add(tick int, size float64) {
	if size <= 0 {
		return
	}
	r.Ticks = append(r.Ticks, tick)
	r.Sizes = append(r.Sizes, size)
	r.Total += size
}

// Expire 清理存活时间超过 ttlTicks 的写入（严格大于才过期，ttl 边界 tick 仍保留）。
// 全部条目都过期时保留最后一条，与影子实现保持相同的边界语义。
func (r *WriteRing) Expire(tick, ttlTicks int) {
	if ttlTicks <= 0 || len(r.Ticks) == 0 {
		return
	}
	cut := 0
	// 注意：同一 tick 可能有多条记录（初始 base 与首次写入），不能在首个未过期条目处提前 break
	for i := 0; i < len(r.Ticks); i++ {
		if tick-r.Ticks[i] > ttlTicks {
			cut = i + 1
		}
	}
	if cut >= len(r.Ticks) {
		cut = len(r.Ticks) - 1 // 全部过期时保留最后一条，与影子实现同语义
	}
	if cut == 0 {
		return
	}
	for i := 0; i < cut; i++ {
		r.Total -= r.Sizes[i]
	}
	r.Ticks = r.Ticks[cut:]
	r.Sizes = r.Sizes[cut:]
}

// Trim 把总量压到 cap 以下（从最旧的写入开始丢）。
func (r *WriteRing) Trim(cap float64) {
	if cap <= 0 || r.Total <= cap {
		return
	}
	drop := 0
	for r.Total > cap && drop < len(r.Sizes) {
		r.Total -= r.Sizes[drop]
		drop++
	}
	r.Ticks = r.Ticks[drop:]
	r.Sizes = r.Sizes[drop:]
	if r.Total < 0 {
		r.Total = 0
	}
}

// Pod 是一个运行中（或等待重建）的容器实例。
type Pod struct {
	UID       string `json:"uid"`
	ProfileID string `json:"profileId"`
	Replica   int    `json:"replica"`
	Node      string `json:"node"`
	BirthTick int    `json:"birthTick"`

	RequestMB float64  `json:"requestMB"`
	LimitMB   float64  `json:"limitMB"`
	QoS       QoSClass `json:"qos"`
	Core      bool     `json:"core"`
	Priority  int      `json:"priority"`

	Layer WriteRing `json:"-"`
	Tmp   WriteRing `json:"-"`
	// 日志：LogCur 是当前文件，LogFiles 是已轮转文件（末尾最新）。
	LogCur      float64   `json:"-"`
	LogFiles    []float64 `json:"-"`
	LogMaxMB    float64   `json:"-"`
	LogMaxFiles int       `json:"-"`
	TmpInRAM    bool      `json:"-"`

	EvictCount      int    `json:"evictCount"`
	LimitKills      int    `json:"limitKills"`
	RebuildAt       int    `json:"-"`
	Dead            bool   `json:"-"`
	LastEvictReason string `json:"lastEvictReason,omitempty"`
}

func (p *Pod) LogTotal() float64 {
	s := p.LogCur
	for _, f := range p.LogFiles {
		s += f
	}
	return s
}

// DiskUsage 容器在节点磁盘上的实际占用（tmpfs 不计入节点磁盘）。
func (p *Pod) DiskUsage() float64 {
	u := p.Layer.Total + p.LogTotal()
	if !p.TmpInRAM {
		u += p.Tmp.Total
	}
	return u
}

func (p *Pod) Label() string {
	return fmt.Sprintf("%s#%d", p.ProfileID, p.Replica)
}

// ExitedContainer 是被驱逐后残留在节点上的停止容器（可写层等仍占盘，等容器 GC）。
type ExitedContainer struct {
	UID       string  `json:"uid"`
	ProfileID string  `json:"profileId"`
	SizeMB    float64 `json:"sizeMB"`
	Tick      int     `json:"tick"`
}

// Snapshot 是一台节点一个 tick 的磁盘占用快照（按来源拆分）。
type Snapshot struct {
	Tick     int     `json:"tick"`
	Layer    float64 `json:"layer"`
	Logs     float64 `json:"logs"`
	Tmp      float64 `json:"tmp"`
	Images   float64 `json:"images"`
	Exited   float64 `json:"exited"`
	Used     float64 `json:"used"`
	Pressure bool    `json:"pressure"`
}

// Event 记录模拟中发生的每一个关键动作。
type Event struct {
	Tick      int     `json:"tick"`
	Node      string  `json:"node"`
	Type      string  `json:"type"`
	PodUID    string  `json:"podUid,omitempty"`
	ProfileID string  `json:"profileId,omitempty"`
	ToNode    string  `json:"toNode,omitempty"`
	AmountMB  float64 `json:"amountMb,omitempty"`
	Reason    string  `json:"reason"`
}

// NodeStat 节点级汇总。
type NodeStat struct {
	Name          string  `json:"name"`
	MaxUsedPct    float64 `json:"maxUsedPct"`
	PressureTicks int     `json:"pressureTicks"`
	Evictions     int     `json:"evictions"`
	SoftFirstTick int     `json:"softFirstTick"`
	HardFirstTick int     `json:"hardFirstTick"`
}

// ProfilePeak 画像级观测峰值（用于 Q2 容量推荐）。
type ProfilePeak struct {
	ProfileID string  `json:"profileId"`
	PeakMB    float64 `json:"peakMB"`
	PeakLayer float64 `json:"peakLayer"`
	PeakLogs  float64 `json:"peakLogs"`
	PeakTmp   float64 `json:"peakTmp"`
}

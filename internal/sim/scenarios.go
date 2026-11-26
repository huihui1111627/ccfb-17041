package sim

import "math"

// 全局模拟参数：14 节点，每节点 100GB；软阈值 85%/宽限期 30 tick（5 分钟），硬阈值 95% 立即驱逐。
const (
	NodeCount      = 14
	NodeCapacityMB = 100 * GB
	SoftPct        = 85
	HardPct        = 95
	SoftGraceTicks = 30
	ReschedDelay   = 3
	BaseImageMB    = 800
	TotalTicks     = 900 // 900 tick × 10 秒 = 2.5 小时
)

// Scenario 描述一个待运行场景。
type Scenario struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Build       func() Config
}

func baseConfig(id, name, desc string, profs []*Profile) Config {
	return Config{
		ID: id, Name: name, Description: desc, Ticks: TotalTicks, Seed: 42,
		NodeCount: NodeCount, NodeCapacityMB: NodeCapacityMB,
		SoftPct: SoftPct, HardPct: HardPct, SoftGraceTicks: SoftGraceTicks,
		ReschedDelay: ReschedDelay, BaseImageMB: BaseImageMB, Profiles: profs,
	}
}

func cloneProfiles(in []*Profile) []*Profile {
	out := make([]*Profile, len(in))
	for i, p := range in {
		cp := *p
		cp.Phases = append([]Phase(nil), p.Phases...)
		out[i] = &cp
	}
	return out
}

// ScenarioDefs 返回除"综合改法"外的全部场景；综合场景依赖基线跑出来的峰值推荐。
func ScenarioDefs() []Scenario {
	return []Scenario{
		{
			ID: "S0", Name: "S0 基线-现状",
			Description: "按事故时的真实配置：批处理无存储请求/上限、日志不轮转、临时目录落在节点磁盘、默认阈值与宽限期",
			Build: func() Config {
				return baseConfig("S0", "S0 基线-现状",
					"按事故时的真实配置：批处理无存储请求/上限、日志不轮转、临时目录落在节点磁盘、默认阈值与宽限期",
					baseProfiles())
			},
		},
		{
			ID: "S1", Name: "S1 改法-存储请求与上限",
			Description: "按基线观测峰值给全部容器设置 ephemeral-storage request/limit；超限容器立即被 limit 驱逐，且 QoS 全部提升到 Burstable 以上",
			Build: func() Config {
				profs := cloneProfiles(baseProfiles())
				rec := RecommendationsFromProfiles(profs)
				for _, p := range profs {
					r := rec[p.ID]
					p.RequestMB = r.RequestMB
					p.LimitMB = r.LimitMB
					p.HasOtherRequests = false
				}
				return baseConfig("S1", "S1 改法-存储请求与上限",
					"按基线观测峰值给全部容器设置 ephemeral-storage request/limit；超限容器立即被 limit 驱逐", profs)
			},
		},
		{
			ID: "S2", Name: "S2 改法-日志轮转",
			Description: "给所有日志不轮转的容器加上 100MB/保留 3 个文件的轮转策略，其余配置不动",
			Build: func() Config {
				profs := cloneProfiles(baseProfiles())
				for _, p := range profs {
					if p.LogMaxMB == 0 {
						p.LogMaxMB = 100
						p.LogMaxFiles = 3
					}
				}
				return baseConfig("S2", "S2 改法-日志轮转",
					"给所有日志不轮转的容器加上 100MB/保留 3 个文件的轮转策略", profs)
			},
		},
		{
			ID: "S3", Name: "S3 改法-临时目录改内存(tmpfs)",
			Description: "所有 tmpHeavy 容器的临时目录改挂 tmpfs：临时文件占用节点内存而非磁盘，写盘大户的磁盘增长被砍掉一大块",
			Build: func() Config {
				profs := cloneProfiles(baseProfiles())
				for _, p := range profs {
					if p.TmpHeavy {
						p.TmpInRAMProf = true
					}
				}
				return baseConfig("S3", "S3 改法-临时目录改内存(tmpfs)",
					"所有 tmpHeavy 容器的临时目录改挂 tmpfs，不计节点磁盘", profs)
			},
		},
		{
			ID: "S4", Name: "S4 改法-阈值与宽限期",
			Description: "软阈值提前到 75%、宽限期缩短到 12 tick（2 分钟）、硬阈值保持 95%，让节点更早开始回收与驱逐",
			Build: func() Config {
				cfg := baseConfig("S4", "S4 改法-阈值与宽限期",
					"软阈值 75%、宽限期 2 分钟、硬阈值 95%", baseProfiles())
				cfg.SoftPct = 75
				cfg.SoftGraceTicks = 12
				return cfg
			},
		},
	}
}

// BuildS5 综合改法需要基线峰值数据，单独构建。
func BuildS5(rec map[string]SizingRec) Config {
	profs := cloneProfiles(baseProfiles())
	for _, p := range profs {
		r := rec[p.ID]
		p.RequestMB = r.RequestMB
		p.LimitMB = r.LimitMB
		p.HasOtherRequests = false
		if p.LogMaxMB == 0 {
			p.LogMaxMB = 100
			p.LogMaxFiles = 3
		}
		if p.TmpHeavy {
			p.TmpInRAMProf = true
		}
	}
	cfg := baseConfig("S5", "S5 综合改法",
		"存储请求/上限 + 日志轮转 + tmpfs + 宽限期缩短到2分钟（阈值保持基线 85%/95%），四管齐下", profs)
	cfg.SoftPct = 85
	cfg.SoftGraceTicks = 12
	return cfg
}

// SizingRec 是单个画像的容量推荐。
type SizingRec struct {
	ProfileID string  `json:"profileId"`
	PeakMB    float64 `json:"peakMb"`
	RequestMB float64 `json:"requestMb"`
	LimitMB   float64 `json:"limitMb"`
	OldQoS    string  `json:"oldQos"`
	NewQoS    string  `json:"newQos"`
	Reason    string  `json:"reason"`
}

// Recommend 依据观测峰值给推荐值。
// request = 峰值向上取整到 256MB；limit 取 1.3 倍 request（最小 512MB），
// 刻意小于节点容量，保证失控写盘会在撑爆节点前被 limit 拦截，而不是设一个比磁盘还大的空限额。
func Recommend(peak float64) (req, limit float64) {
	req = math.Ceil(peak/256) * 256
	if req < 256 {
		req = 256
	}
	limit = math.Ceil(req*1.3/256) * 256
	if limit < 512 {
		limit = 512
	}
	return req, limit
}

// RecommendationsFromProfiles 在跑模拟前用解析峰值（不依赖引擎）给出推荐。
func RecommendationsFromProfiles(profs []*Profile) map[string]SizingRec {
	out := map[string]SizingRec{}
	for _, p := range profs {
		peak := AnalyticPeak(p, TotalTicks)
		req, limit := Recommend(peak)
		old := p.EffectiveQoS()
		cp := *p
		cp.RequestMB, cp.LimitMB, cp.HasOtherRequests = req, limit, false
		out[p.ID] = SizingRec{
			ProfileID: p.ID, PeakMB: peak, RequestMB: req, LimitMB: limit,
			OldQoS: string(old), NewQoS: string(cp.EffectiveQoS()),
			Reason: "按画像写盘速率解析出的 2.5 小时峰值取 256MB 整数倍为 request，limit 留 2 倍余量",
		}
	}
	return out
}

// AnalyticPeak 不跑引擎，直接按速率公式算单容器磁盘占用峰值（与引擎增长规则独立实现）。
func AnalyticPeak(p *Profile, ticks int) float64 {
	// 分段速率 → 前缀和，逐 tick 枚举；日志按轮转规则独立模拟，tmp 按容量裁剪。
	tmp := 0.0
	layerRing := WriteRing{}
	tmpRing := WriteRing{}
	logCur := 0.0
	var logFiles []float64
	peak := p.LayerBaseMB
	if p.LayerBaseMB > 0 {
		layerRing.Add(0, p.LayerBaseMB)
	}
	for t := 0; t < ticks; t++ {
		ph := p.PhaseAt(t)
		if ph.LayerRate > 0 {
			layerRing.Add(t, ph.LayerRate)
		}
		layerRing.Expire(t, p.LayerTtlTicks)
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
					logFiles = logFiles[len(logFiles)-(maxKept):]
				}
			}
		}
		if ph.TmpRate > 0 {
			tmpRing.Add(t, ph.TmpRate)
		}
		if p.TmpCapMB > 0 {
			tmpRing.Trim(p.TmpCapMB)
		}
		logs := logCur
		for _, f := range logFiles {
			logs += f
		}
		tmp = tmpRing.Total
		if p.TmpInRAMProf {
			tmp = 0
		}
		u := layerRing.Total + logs + tmp
		if u > peak {
			peak = u
		}
	}
	return peak
}

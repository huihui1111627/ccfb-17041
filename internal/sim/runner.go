package sim

import "fmt"

// RunBundle 是一次完整跑批的全部结果。
type RunBundle struct {
	Results     []*ScenarioResult    `json:"results"`
	Q2          []Q2Table            `json:"q2"`
	Recommend   map[string]SizingRec `json:"recommend"`
	Comparisons ScenarioComparison   `json:"comparisons"`
	TickSecs    int                  `json:"tickSecs"`
	SoftPct     float64              `json:"softPct"`
	HardPct     float64              `json:"hardPct"`
	CapacityMB  float64              `json:"capacityMb"`
}

// ScenarioComparison 是 Q4 的改前/改后对比。
type ScenarioComparison struct {
	Rows []CompareRow `json:"rows"`
}

// CompareRow 单个场景相对基线的核心指标。
type CompareRow struct {
	ID              string  `json:"id"`
	Name            string  `json:"name"`
	Evictions       int     `json:"evictions"`
	CoreEvictions   int     `json:"coreEvictions"`
	LimitKills      int     `json:"limitKills"`
	MaxNodeUsedPct  float64 `json:"maxNodeUsedPct"`
	NodesInPressure int     `json:"nodesInPressure"`
	StableSecs      int     `json:"stableSecs"`
	PredMatchRate   float64 `json:"predMatchRate"`
}

// RunAll 跑全部场景（S0..S4 + 综合 S5），返回完整结果。
func RunAll() *RunBundle {
	defs := ScenarioDefs()
	bundle := &RunBundle{
		TickSecs: TickSecs, SoftPct: SoftPct, HardPct: HardPct, CapacityMB: NodeCapacityMB,
		Recommend: map[string]SizingRec{},
	}

	var s0Peaks map[string]ProfilePeak
	resultsByID := map[string]*ScenarioResult{}

	for _, sc := range defs {
		cfg := sc.Build()
		res := runOne(cfg)
		bundle.Results = append(bundle.Results, res)
		resultsByID[sc.ID] = res
		if sc.ID == "S0" {
			s0Peaks = map[string]ProfilePeak{}
			for _, pk := range res.Peaks {
				s0Peaks[pk.ProfileID] = pk
			}
		}
	}

	// Q2：以基线引擎实测峰值为准（解析峰值用于事前预测，两路互相印证），
	// request=峰值取整 256MB，limit=2×request，保证正常行为永远不触 limit。
	recs := RecommendationsFromProfiles(baseProfiles())
	s0Result := resultsByID["S0"]
	s0Peaks = map[string]ProfilePeak{}
	for _, pk := range s0Result.Peaks {
		s0Peaks[pk.ProfileID] = pk
	}
	for id := range recs {
		pk := s0Peaks[id]
		req, limit := Recommend(pk.PeakMB)
		prof := ProfileByID(baseProfiles(), id)
		// 写盘大户（batch 层且无 limit）的事故峰值本身就是失控值，不能按它放大限额；
		// 改用固定的紧凑上限，保证在撑爆节点（100GB）之前被 limit 直接拦截。
		if prof.Tier == "batch" && prof.LimitMB == 0 {
			req = 4096
			limit = 16384 // 16GB：容纳正常工作集，失控写到 16GB 即被精准驱逐
		}
		old := prof.EffectiveQoS()
		cp := *prof
		cp.RequestMB, cp.LimitMB, cp.HasOtherRequests = req, limit, false
		rec := SizingRec{
			ProfileID: id, PeakMB: pk.PeakMB, RequestMB: req, LimitMB: limit,
			OldQoS: string(old), NewQoS: string(cp.EffectiveQoS()),
			Reason: "以基线实测峰值取 256MB 整数倍为 request，limit 取 1.3 倍且小于节点容量；正常行为不触 limit，失控写盘在撑爆节点前即被拦截",
		}
		if prof.Tier == "batch" && prof.LimitMB == 0 {
			rec.Reason = "事故峰值是失控值不能作为限额依据；固定 4GB request/16GB limit，正常工作集够用，失控写到 16GB 即被精准驱逐，不殃及同节点其他服务"
		}
		recs[id] = rec
		bundle.Recommend[id] = rec
	}
	bundle.Q2 = BuildQ2Table(baseProfiles(), s0Peaks, recs)

	// S5 综合改法（依赖上面的推荐）
	s5cfg := BuildS5(recs)
	s5 := runOne(s5cfg)
	bundle.Results = append(bundle.Results, s5)
	resultsByID["S5"] = s5

	// Q4 对比表
	order := []string{"S0", "S1", "S2", "S3", "S4", "S5"}
	for _, id := range order {
		r := resultsByID[id]
		matchRate := 0.0
		if len(r.Matches) > 0 {
			matchRate = float64(r.MatchedOK) / float64(len(r.Matches)) * 100
		}
		bundle.Comparisons.Rows = append(bundle.Comparisons.Rows, CompareRow{
			ID: r.ID, Name: r.Name, Evictions: r.Evictions, CoreEvictions: r.CoreEvictions,
			LimitKills: r.LimitKills, MaxNodeUsedPct: r.MaxNodeUsedPct,
			NodesInPressure: r.NodesInPressure, StableSecs: r.StableSecs, PredMatchRate: matchRate,
		})
	}
	return bundle
}

func runOne(cfg Config) *ScenarioResult {
	// 主引擎与影子模拟器必须从同一个未运行的初始状态分别独立推进，
	// 否则影子会错误地播种到主引擎的终点状态上。
	eng := NewEngine(cfg)
	pred := PredictNodePressure(eng) // 运行前闭式预测
	sh := newShadow(cfg)
	sh.SeedFrom(eng)
	eng.Run()
	sh.run()
	matches := CompareShadow(eng, sh)
	spread := AnalyzeSpread(cfg, eng, "batch-burst")
	res := Aggregate(cfg, eng, matches, pred, spread)
	return res
}

// PrintSummary 打印文本摘要（CLI 用）。
func (b *RunBundle) PrintSummary() {
	fmt.Println("================ 场景对比（Q4） ================")
	fmt.Printf("%-4s %-22s %6s %6s %6s %8s %8s %10s %10s\n",
		"ID", "场景", "驱逐", "核心", "limit", "峰值%", "压力节点", "稳定(s)", "预测命中%")
	for _, r := range b.Comparisons.Rows {
		st := r.StableSecs
		stStr := fmt.Sprintf("%d", st)
		if st < 0 {
			stStr = "未稳定"
		}
		fmt.Printf("%-4s %-22s %6d %6d %6d %8.1f %8d %10s %10.1f\n",
			r.ID, trunc(r.Name, 20), r.Evictions, r.CoreEvictions, r.LimitKills,
			r.MaxNodeUsedPct, r.NodesInPressure, stStr, r.PredMatchRate)
	}
}

func trunc(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + ".."
}

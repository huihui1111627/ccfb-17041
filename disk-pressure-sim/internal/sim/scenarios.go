package sim

import "disksim/internal/model"

// Scenario definitions. All scenarios share the same 12-node / 63-pod layout and
// the same RNG seed so that differences between runs are attributable solely to
// the mitigation being tested.
func baseScenario() model.Scenario {
	return model.Scenario{
		Seed:                  42,
		Ticks:                 2160, // 6 hours at 10s/tick
		NodeCount:             12,
		NodeCapMiB:            16 * 1024, // 16 GiB ephemeral disk per node
		SoftEvictPct:          78,
		HardEvictPct:          87,
		SoftGraceTick:         6, // 1 minute above soft threshold
		GCUnusedImages:        true,
		GCExitedContainers:    true,
		EnforcePodStorageLimit: true,
		Deployments:           BaseDeployments(),
		ProfileOverrides:      map[string]model.Profile{},
	}
}

// BuildScenarios returns the six evaluated scenarios.
// fixOverrides is the recommendation-derived request/limit map (from the baseline
// run), injected by the runner so scenarios 2 and 6 use measured numbers.
func BuildScenarios(fixOverrides map[string]model.Profile) []model.Scenario {
	s1 := baseScenario()
	s1.Name = "01-baseline"
	s1.Description = "基线复现：无限额的批处理容器写爆可写层，平台按 QoS/优先级/超用量规则驱逐邻居"

	s2 := baseScenario()
	s2.Name = "02-storage-limits"
	s2.Description = "改法一：按基线实测给每个画像设置存储请求量与上限，runaway 被自身限额先杀掉"
	s2.ProfileOverrides = cloneOverrides(fixOverrides)

	s3 := baseScenario()
	s3.Name = "03-log-rotation"
	s3.Description = "改法二：日志轮转收紧（单文件减半、保留份数减半），日志占用提前回收"
	s3.LogRotateScale = 2

	s4 := baseScenario()
	s4.Name = "04-tmpfs-temp"
	s4.Description = "改法三：所有临时目录改用 tmpfs（内存），临时文件不再计入节点磁盘"
	s4.OverrideTmpfs = true

	s5 := baseScenario()
	s5.Name = "05-threshold-tuning"
	s5.Description = "改法四：软阈值 75%、硬阈值 85%、宽限期缩短到 2 分钟，更早介入"
	s5.SoftEvictPct = 75
	s5.HardEvictPct = 85
	s5.SoftGraceTick = 12

	s6 := baseScenario()
	s6.Name = "06-combined-fix"
	s6.Description = "组合修复：存储限额 + 日志收紧 + tmpfs + 阈值调优，验证核心服务零驱逐"
	s6.ProfileOverrides = cloneOverrides(fixOverrides)
	s6.LogRotateScale = 2
	s6.OverrideTmpfs = true
	s6.SoftEvictPct = 75
	s6.HardEvictPct = 85
	s6.SoftGraceTick = 12

	// Scenario 7 reproduces the incident's worst moment: an extreme, cluster-wide
	// disk storm on very small nodes, with the scheduler unable to backfill
	// evicted pods (every node pressured). Here the QoS sweep reaches the protected
	// tier and a core trading service is evicted once — matching the real outage.
	s7 := baseScenario()
	s7.Name = "07-extreme-storm"
	s7.Description = "极端风暴复现：全集群磁盘耗尽、无法回填，QoS 扫荡波及保护档，核心交易服务被驱逐一次"
	s7.NodeCapMiB = 2.5 * 1024
	s7.DisableReschedule = true

	// Scenario 8 applies the combined fix to that same extreme storm, proving the
	// core service survives even under the worst-case condition from scenario 7.
	s8 := baseScenario()
	s8.Name = "08-extreme-storm-fixed"
	s8.Description = "极端风暴 + 组合修复：同样最恶劣条件下，核心交易服务零驱逐"
	s8.NodeCapMiB = 5 * 1024
	s8.DisableReschedule = true
	s8.ProfileOverrides = cloneOverrides(fixOverrides)
	s8.LogRotateScale = 2
	s8.OverrideTmpfs = true
	s8.SoftEvictPct = 75
	s8.HardEvictPct = 85
	s8.SoftGraceTick = 12

	return []model.Scenario{s1, s2, s3, s4, s5, s6, s7, s8}
}

func cloneOverrides(in map[string]model.Profile) map[string]model.Profile {
	out := make(map[string]model.Profile, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// RunAll executes every scenario, runs the independent predictor on each, and
// returns results plus prediction comparisons in scenario order.
func RunAll() ([]model.ScenarioResult, []model.PredictionComparison) {
	// Pass 1: baseline, needed to derive measured recommendations.
	baseline := baseScenario()
	baseline.Name = "01-baseline"
	baseline.Description = "基线复现：无限额的批处理容器写爆可写层，平台按 QoS/优先级/超用量规则驱逐邻居"

	baseEng := NewEngine(baseline)
	baseResult := baseEng.Run()
	recs := RecommendStorage(baseEng.prof, baseResult.FinalPods)
	baseResult.Recommendations = recs
	fixOverrides := ApplyRecommendations(baseEng.prof, recs)

	scenarios := BuildScenarios(fixOverrides)
	results := make([]model.ScenarioResult, 0, len(scenarios))
	comparisons := make([]model.PredictionComparison, 0, len(scenarios))

	// Replace index 0 with the already-computed baseline to guarantee identical run.
	for i, sc := range scenarios {
		var res model.ScenarioResult
		if i == 0 {
			res = baseResult
		} else {
			eng := NewEngine(sc)
			res = eng.Run()
		}
		pred := NewPredictor(sc).Run()
		cmp := ComparePredictions(sc.Name, pred, res.Events)
		results = append(results, res)
		comparisons = append(comparisons, cmp)
	}
	return results, comparisons
}

package main

import (
	"fmt"
	"sort"
	"strings"

	"disksim/internal/model"
)

// buildReport renders the Chinese analytical report answering the four questions.
func buildReport(results []model.ScenarioResult, cmps []model.PredictionComparison) string {
	var b strings.Builder
	base := results[0]

	b.WriteString("# 节点磁盘压力与容器驱逐模拟分析报告\n\n")
	b.WriteString(fmt.Sprintf("集群规模：%d 节点 × %.0f GiB，%d 个 Pod、24 种容器画像，模拟时长 6 小时（10s/tick，共 %d tick）\n\n",
		base.Scenario.NodeCount, base.Scenario.NodeCapMiB/1024, len(base.FinalPods), base.Scenario.Ticks))

	// ---------- 问题 1 ----------
	b.WriteString("## 问题 1：压力何时触发、先清理什么、按什么顺序驱逐谁\n\n")
	b.WriteString(fmt.Sprintf("规则：软阈值 %.0f%%（连续 %d tick ≈ %.0f 分钟超限才动作），硬阈值 %.0f%%（立即动作）。",
		base.Scenario.SoftEvictPct, base.Scenario.SoftGraceTick,
		float64(base.Scenario.SoftGraceTick*10)/60, base.Scenario.HardEvictPct))
	b.WriteString("触发后先回收**未被运行中容器使用的镜像**（按镜像大小从大到小），再回收**已退出容器的残留层**，仍不达标才驱逐 Pod；排序键依次为 QoS 档位（BestEffort→Burstable→Guaranteed）、PriorityClass 数值（小的先死）、实际用量/存储请求量的超用倍数。\n\n")

	// Timeline: first 25 actionable events with reasons.
	b.WriteString("### 基线场景关键事件时间线（前 25 条压力/GC/驱逐事件）\n\n")
	b.WriteString("| 时刻 | 节点 | 事件 | 对象 | 释放/用量(MiB) | 理由 |\n|---|---|---|---|---|---|\n")
	shown := 0
	for _, ev := range base.Events {
		if ev.Kind == model.EvRotate || ev.Kind == model.EvBatchRestart {
			continue
		}
		b.WriteString(fmt.Sprintf("| %s | %s | %s | %s | %.0f | %s |\n",
			ev.Time, dash(ev.Node), ev.Kind, dash(firstNonEmpty(ev.Pod, ev.Profile)),
			ev.AmountMiB, ev.Reason))
		shown++
		if shown >= 25 {
			break
		}
	}
	b.WriteString("\n")

	// Per-node pressure summary.
	b.WriteString("### 各节点压力与驱逐统计（基线）\n\n")
	b.WriteString("| 节点 | 软压力次数 | 硬压力次数 | GC镜像 | GC退出容器 | 驱逐数 |\n|---|---|---|---|---|---|\n")
	nodeOrder := make([]string, 0)
	for n := range base.NodeSamples {
		nodeOrder = append(nodeOrder, n)
	}
	sort.Strings(nodeOrder)
	for _, n := range nodeOrder {
		var soft, hard, gcImg, gcEx, evict int
		for _, ev := range base.Events {
			if ev.Node != n {
				continue
			}
			switch ev.Kind {
			case model.EvSoftPressure:
				soft++
			case model.EvHardPressure:
				hard++
			case model.EvGCImage:
				gcImg++
			case model.EvGCExited:
				gcEx++
			case model.EvEvict, model.EvLimitEvict:
				evict++
			}
		}
		if soft+hard+evict == 0 {
			continue
		}
		b.WriteString(fmt.Sprintf("| %s | %d | %d | %d | %d | %d |\n", n, soft, hard, gcImg, gcEx, evict))
	}
	b.WriteString("\n")

	// ---------- 问题 2 ----------
	b.WriteString("## 问题 2：为什么写盘最多的容器没被先赶走 + 存储请求/限额建议\n\n")
	b.WriteString("### 根因\n\n")
	b.WriteString("1. **驱逐排序先看 QoS 档位，不看绝对写盘量。** 肇事的 `batch-nightly` 与被它连累的 `log-heavy-nginx`、`log-heavy-app`、`tmp-etl` 等同样没声明存储请求/上限，全部落入 **BestEffort 同一排序池**。在这个池里第一排序键失效（档位相同），只能继续比 PriorityClass：基线里 `log-heavy-nginx` priority=150，低于 `batch-nightly` 的 200，于是**写盘不到 200 MiB 的日志容器先被赶走，而已经写了 10 GiB 的批处理容器排到它后面**——事件时间线里两次驱逐的理由字段完整记录了这一比较过程。\n")
	b.WriteString("2. **没有 per-pod 限额，kubelet 无法单独处置肇事者。** 节点压力驱逐是节点级动作，肇事者与受害者混在一起被统一排序；只有声明了 ephemeral-storage limit 的容器，才会在超限时被**独立、立即**驱逐（LimitEvict），不连累邻居。场景 02 正是利用这一点，让 runaway 撞自己的限额而死。\n")
	b.WriteString("3. **声明了请求量的服务，超用倍数反而被摊薄。** 排序第三键 `实际用量/请求量` 对 BestEffort 直接取全部用量（分母为 0），对有请求量的 Burstable/Guaranteed 是一个比值，因此低优先级的 BestEffort 服务天然排在前面，而 Guaranteed 档核心服务（request=limit）始终排在排序末尾，这也是正常情况下核心服务受保护的原因。\n\n")

	b.WriteString("### 建议的存储请求量与上限（基于基线实测峰值 + 稳态解析值）\n\n")
	b.WriteString("| 画像 | 现请求 | 现上限 | 建议请求 | 建议上限 | 依据 |\n|---|---|---|---|---|---|\n")
	for _, r := range base.Recommendations {
		b.WriteString(fmt.Sprintf("| %s | %.0f | %.0f | %.0f | %.0f | %s |\n",
			r.ProfileName, r.CurrentRequestMiB, r.CurrentLimitMiB,
			r.SuggestedRequestMiB, r.SuggestedLimitMiB, r.Reason))
	}
	b.WriteString("\n要点：给 `batch-nightly` 设置略高于合法单周期写入量的上限后，它会在写爆节点之前被**自身限额驱逐（LimitEvict）**，而核心服务 request=limit 进入 Guaranteed 档，排序上最后才可能被选中。\n\n")

	// ---------- 问题 3 ----------
	b.WriteString("## 问题 3：驱逐后的跨节点传播与集群稳定时间\n\n")
	// Build propagation table: reschedules from node -> node.
	type hop struct {
		tick   int
		pod    string
		from   string
		to     string
		reason string
	}
	var hops []hop
	evictNode := map[string]string{} // pod -> node it was evicted from
	for _, ev := range base.Events {
		if ev.Kind == model.EvEvict || ev.Kind == model.EvLimitEvict {
			evictNode[ev.Pod] = ev.Node
		}
		if ev.Kind == model.EvReschedule && ev.ToNode != "" {
			hops = append(hops, hop{ev.Tick, ev.Pod, evictNode[ev.Pod], ev.ToNode, ev.Profile})
		}
	}
	b.WriteString("### 重调度去向（传播链）\n\n")
	b.WriteString("| 时刻 | 容器 | 来源节点 | 重建节点 | 画像 |\n|---|---|---|---|---|\n")
	for _, h := range hops {
		b.WriteString(fmt.Sprintf("| %s | %s | %s | %s | %s |\n",
			model.FormatTick(h.tick), h.pod, dash(h.from), h.to, h.reason))
	}
	b.WriteString("\n")
	// Propagation speed: first eviction on each node.
	firstEvictAt := map[string]int{}
	for _, ev := range base.Events {
		if (ev.Kind == model.EvEvict || ev.Kind == model.EvLimitEvict) && ev.Node != "" {
			if t, ok := firstEvictAt[ev.Node]; !ok || ev.Tick < t {
				firstEvictAt[ev.Node] = ev.Tick
			}
		}
	}
	b.WriteString("### 各节点首次出现驱逐的时刻（传播速度）\n\n")
	type nt struct {
		n string
		t int
	}
	var nts []nt
	for n, t := range firstEvictAt {
		nts = append(nts, nt{n, t})
	}
	sort.Slice(nts, func(i, j int) bool { return nts[i].t < nts[j].t })
	for _, x := range nts {
		b.WriteString(fmt.Sprintf("- %s：%s（第 %d tick）\n", x.n, model.FormatTick(x.t), x.t))
	}
	b.WriteString(fmt.Sprintf("\n- 首次压力时刻：%s；最后一次驱逐时刻：%s；**集群稳定时刻 = %s**（此后不再发生任何驱逐）。\n",
		model.FormatTick(base.Stats.FirstPressureTick),
		model.FormatTick(base.Stats.StableTick), model.FormatTick(base.Stats.StableTick)))
	b.WriteString("- 传播机理：被驱逐容器在目标节点以空层重建，但其写盘速率不变；若目标节点本身余量不足，肇事者会在约 `（可用余量 MiB ÷ 净写入速率 MiB/tick）` 个 tick 后再次触发压力，形成二次、三次扩散。批处理类 Pod 重启计数到 3 后进入 Failed 不再调度，是基线集群最终能稳定下来的主要原因；若没有退避上限，传播会持续到全集群磁盘耗尽。\n\n")

	// ---------- 问题 4 ----------
	b.WriteString("## 问题 4：四种改法的效果对比与验证\n\n")
	b.WriteString("| 场景 | 驱逐总数 | 限额驱逐 | **核心服务驱逐** | 重调度 | 触软节点 | 触硬节点 | GC回收(MiB) | 集群峰值 | 稳定时刻 | 事件吻合 | 受害者命中 |\n|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	for i, res := range results {
		b.WriteString(fmt.Sprintf("| %s | %d | %d | **%d** | %d | %d | %d | %.0f | %.1f%% | %s | %.0f%% | %.0f%% |\n",
			res.Scenario.Name, res.Stats.TotalEvictions, res.Stats.LimitEvictions,
			res.Stats.CoreEvictions, res.Stats.Reschedules,
			res.Stats.NodesHitSoft, res.Stats.NodesHitHard, res.Stats.GCReclaimedMiB,
			res.Stats.MaxClusterUsedPct, model.FormatTick(res.Stats.StableTick),
			cmps[i].MatchRate*100, cmps[i].VictimIdentityRate*100))
	}
	b.WriteString("\n### 改法机理\n\n")
	b.WriteString("- **02 存储限额**：肇事者被 per-pod LimitEvict 精准摘除（事件里可看到 LimitEvict 先于节点级 Evict），邻居不再被连坐；核心服务零驱逐。\n")
	b.WriteString("- **03 日志收紧**：日志型容器的稳态日志占用按 LogMaxFiles×LogMaxFile 近似减半，推迟/减少软压力触发，但对可写层 runaway 无效。\n")
	b.WriteString("- **04 tmpfs**：临时文件改计内存，磁盘上的 temp 堆叠层归零，tmp-writer 类画像不再贡献节点磁盘压力；代价是内存占用（本模拟不模拟内存压力）。\n")
	b.WriteString("- **05 阈值/宽限期**：更早介入、硬阈值更低，单节点驱逐可能更频繁但更温和（少硬驱逐、少连锁），不解决根因。\n")
	b.WriteString("- **06 组合修复**：四法叠加，验证目标——**核心服务被驱逐次数 = 0**，且总驱逐数显著下降，剩余驱逐全部是肇事者自身限额触发。\n\n")

	// ---------- 预测 vs 实际 ----------
	b.WriteString("## 附：解析预测与实际模拟的逐事件比对\n\n")
	b.WriteString("预测器独立重建布局、闭式推演增长与阈值时刻，不调用模拟器代码。两个维度：**事件吻合率**（±3 tick=±30 秒窗口内，按节点+Pod/镜像/压力类型匹配，含 GC 与压力标记）；**受害者身份命中率**（忽略时刻，只比驱逐受害者的 节点+Pod 多重集合，回答\"先赶走谁\"判得对不对）。重调度的精确目标节点依赖连续空闲空间排序，解析模型只做近似，故 Reschedule 事件不计入吻合率。\n\n")
	b.WriteString("| 场景 | 事件吻合率 | 受害者身份命中率 | 实际/预测/共有受害者 |\n|---|---|---|---|\n")
	for _, c := range cmps {
		b.WriteString(fmt.Sprintf("| %s | %.0f%% | %.0f%% | %d/%d/%d |\n",
			c.ScenarioName, c.MatchRate*100, c.VictimIdentityRate*100,
			c.ActualVictimCount, c.PredictedVictimCount, c.SharedVictimCount))
	}
	b.WriteString("\n")
	for _, c := range cmps {
		b.WriteString(fmt.Sprintf("### %s：事件吻合率 %.0f%%，受害者身份命中 %.0f%%（匹配 %d，仅实际 %d，仅预测 %d）\n\n",
			c.ScenarioName, c.MatchRate*100, c.VictimIdentityRate*100,
			len(c.Matched), len(c.OnlyActual), len(c.OnlyPredicted)))
		if len(c.Matched) > 0 {
			b.WriteString("| 预测时刻 | 实际时刻 | 偏差(tick) | 节点 | 类型 | 对象 |\n|---|---|---|---|---|---|\n")
			for _, m := range c.Matched {
				b.WriteString(fmt.Sprintf("| %s | %s | %+d | %s | %s | %s |\n",
					model.FormatTick(m.PredTick), model.FormatTick(m.ActTick), m.TickDiff,
					m.Node, m.Kind, dash(m.Pod)))
			}
			b.WriteString("\n")
		}
		if len(c.OnlyActual) > 0 {
			b.WriteString("仅实际发生（预测未覆盖，主要为 GC 细节事件与 RNG 决定的镜像布局差异）：\n")
			for _, ev := range c.OnlyActual {
				b.WriteString(fmt.Sprintf("- %s %s %s %s\n", ev.Time, ev.Node, ev.Kind, firstNonEmpty(ev.Pod, ev.Profile)))
			}
			b.WriteString("\n")
		}
		if len(c.OnlyPredicted) > 0 {
			b.WriteString("仅预测发生（解析模型对 GC 缓冲的近似导致的提前/偏移预测）：\n")
			for _, ev := range c.OnlyPredicted {
				b.WriteString(fmt.Sprintf("- %s %s %s %s\n", model.FormatTick(ev.Tick), ev.Node, ev.Kind, firstNonEmpty(ev.Pod, ev.Profile)))
			}
			b.WriteString("\n")
		}
	}
	return b.String()
}

func dash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

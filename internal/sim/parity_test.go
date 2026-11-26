package sim

import "testing"

// TestShadowParity 逐 tick 对比主引擎与独立影子模拟器的全部内部状态：
// 容器集合、每个容器的磁盘占用、节点总占用。任何一套实现的偏差都会在这里暴露。
func TestShadowParity(t *testing.T) {
	for _, idx := range []int{0, 1, 2, 3, 4} {
		cfg := ScenarioDefs()[idx].Build()
		eng := NewEngine(cfg)
		sh := newShadow(cfg)
		sh.SeedFrom(eng)
		for tick := 0; tick < cfg.Ticks; tick++ {
			eng.tick = tick // 手动驱动时同步引擎时钟（Run() 内部会自行赋值）
			eng.grow()
			sh.grow(tick)
			eng.rebuild()
			sh.rebuild(tick)
			eng.enforceLimits()
			sh.limits(tick)
			for _, n := range eng.nodes {
				eng.evaluateNode(n)
			}
			for _, n := range sh.nodes {
				sh.evaluate(n, tick)
			}
			eng.snapshot()
			for _, n := range eng.nodes {
				sn := sh.nodeByName[n.Name]
				if len(n.Pods) != len(sn.pods) {
					t.Fatalf("scenario %s tick %d %s pod count engine=%d shadow=%d",
						cfg.ID, tick, n.Name, len(n.Pods), len(sn.pods))
				}
				for uid, p := range n.Pods {
					sp := sn.pods[uid]
					if sp == nil {
						t.Fatalf("scenario %s tick %d %s: %s missing in shadow", cfg.ID, tick, n.Name, uid)
					}
					if d := p.DiskUsage() - sp.disk(); d > 0.5 || d < -0.5 {
						t.Fatalf("scenario %s tick %d %s %s usage engine=%.2f shadow=%.2f",
							cfg.ID, tick, n.Name, uid, p.DiskUsage(), sp.disk())
					}
				}
				if d := n.Used() - sn.used(); d > 1 || d < -1 {
					t.Fatalf("scenario %s tick %d %s node used engine=%.2f shadow=%.2f",
						cfg.ID, tick, n.Name, n.Used(), sn.used())
				}
			}
		}
		t.Logf("scenario %s parity OK", cfg.ID)
	}
}

// TestAnalyticPeak 校验闭式解析峰值与引擎实测峰值同量级。
// 注意：带 limit 的画像在引擎里会因超限被驱逐清零，实测峰值被 limit 截断，
// 因此解析峰值（无 limit 干扰的理论值）允许显著大于实测；只要求解析值不低于实测且偏差可解释。
func TestAnalyticPeak(t *testing.T) {
	cfg := ScenarioDefs()[0].Build()
	eng := NewEngine(cfg)
	eng.Run()
	for _, p := range cfg.Profiles {
		analytic := AnalyticPeak(p, cfg.Ticks)
		observed := eng.Peaks[p.ID].PeakMB
		if analytic+1 < observed {
			t.Errorf("profile %s analytic peak=%.1f 低于实测=%.1f，解析公式漏算了增长",
				p.ID, analytic, observed)
		}
		// 无 limit 画像：理论与实测应接近；重调度清零会让实测偏小，容差放到 16GB（约一次突发量级）
		if p.LimitMB == 0 {
			diff := analytic - observed
			if diff < 0 {
				diff = -diff
			}
			if diff > 16384 {
				t.Errorf("无 limit 画像 %s analytic=%.1f observed=%.1f diff=%.1f 过大",
					p.ID, analytic, observed, diff)
			}
		}
	}
}

// TestRanking 验证驱逐排序的核心语义：BestEffort 安静容器排在 Burstable 写盘大户之前。
func TestRanking(t *testing.T) {
	be := &Pod{UID: "be", QoS: QoSBestEffort, Priority: 60}
	be.Layer.Add(0, 100)
	burst := &Pod{UID: "burst", QoS: QoSBurstable, Priority: 10}
	burst.Layer.Add(0, 50000)
	guar := &Pod{UID: "guar", QoS: QoSGuaranteed, RequestMB: 2048, Priority: 100}
	guar.Layer.Add(0, 2000)
	ranked := rankEvictions(map[string]*Pod{"be": be, "burst": burst, "guar": guar})
	if ranked[0].pod.UID != "be" {
		t.Fatalf("expected BestEffort quiet pod first, got %s", ranked[0].pod.UID)
	}
	if ranked[1].pod.UID != "burst" {
		t.Fatalf("expected Burstable writer second, got %s", ranked[1].pod.UID)
	}
	if ranked[2].pod.UID != "guar" {
		t.Fatalf("expected Guaranteed pod last, got %s", ranked[2].pod.UID)
	}
}

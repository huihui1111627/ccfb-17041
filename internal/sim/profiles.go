package sim

// 速率单位：MB/tick（1 tick = 10 秒）。logMaxMB=0 表示日志不轮转。
// 画像分四层：core（核心交易）/ general（普通服务）/ batch（批处理）/ infra（基础设施）。
func baseProfiles() []*Profile {
	return []*Profile{
		// ---------------- 核心交易层 ----------------
		{
			ID: "core-payment", Name: "核心交易-支付", Tier: "core", Replicas: 6,
			ImageMB: 800, Priority: 100, Core: true,
			RequestMB: 2048, LimitMB: 2048, // request==limit → Guaranteed
			LayerBaseMB: 60, LayerTtlTicks: 300, LogMaxMB: 200, LogMaxFiles: 3,
			Phases: []Phase{{StartTick: 0, EndTick: -1, LayerRate: 0.2, LogRate: 0.5}},
		},
		{
			ID: "core-gateway", Name: "核心交易-网关", Tier: "core", Replicas: 5,
			ImageMB: 600, Priority: 95, Core: true,
			RequestMB: 1024, LimitMB: 3072,
			LayerBaseMB: 40, LayerTtlTicks: 300, LogMaxMB: 300, LogMaxFiles: 4,
			Phases: []Phase{{StartTick: 0, EndTick: -1, LayerRate: 0.1, LogRate: 1.2}},
		},
		{
			// 部署时漏配所有资源请求的核心服务 → 沦为 BestEffort，磁盘压力下会被排在写盘大户前面先赶走。
			// 这是事故里"核心交易服务也被赶掉一次"的直接原因；S1/S5 给它补上 request 后即升级受保护。
			ID: "core-auth", Name: "核心交易-鉴权", Tier: "core", Replicas: 4,
			ImageMB: 500, Priority: 98, Core: true, ColocateWith: "batch-burst",
			LayerBaseMB: 30, LayerTtlTicks: 300, LogMaxMB: 200, LogMaxFiles: 2,
			Phases: []Phase{{StartTick: 0, EndTick: -1, LayerRate: 0.05, LogRate: 0.3}},
		},
		{
			ID: "core-ledger", Name: "核心交易-账务", Tier: "core", Replicas: 4,
			ImageMB: 900, Priority: 97, Core: true,
			RequestMB: 2048, LimitMB: 4096,
			LayerBaseMB: 80, LayerTtlTicks: 600, LogMaxMB: 250, LogMaxFiles: 3,
			Phases: []Phase{{StartTick: 0, EndTick: -1, LayerRate: 0.4, LogRate: 0.6}},
		},
		{
			// 只申请了 CPU/内存、没有存储请求的核心服务 —— QoS 仍是 Burstable，但存储因子按无请求处理
			ID: "core-risk", Name: "核心交易-风控", Tier: "core", Replicas: 3,
			ImageMB: 700, Priority: 90, Core: true, HasOtherRequests: true,
			LayerBaseMB: 50, LayerTtlTicks: 400, LogMaxMB: 400, LogMaxFiles: 5,
			Phases: []Phase{{StartTick: 0, EndTick: -1, LayerRate: 0.1, LogRate: 0.8}},
		},

		// ---------------- 普通服务层 ----------------
		{
			// 完全没设任何请求/上限的安静服务：BestEffort，压力一来最先被赶走
			ID: "api-server", Name: "普通-API服务", Tier: "general", Replicas: 6,
			ImageMB: 450, Priority: 60,
			LayerBaseMB: 30, LayerTtlTicks: 0, LogMaxMB: 0, // 日志不轮转，900 tick 累积约 5.4GB/实例
			Phases: []Phase{{StartTick: 0, EndTick: -1, LayerRate: 0.05, LogRate: 6.0}},
		},
		{
			ID: "session-cache", Name: "普通-会话缓存", Tier: "general", Replicas: 5,
			ImageMB: 350, Priority: 55,
			LayerBaseMB: 20, TmpHeavy: true, LogMaxMB: 150, LogMaxFiles: 2,
			Phases: []Phase{{StartTick: 0, EndTick: -1, LayerRate: 0.1, LogRate: 0.2, TmpRate: 0.6}},
		},
		{
			ID: "report-gen", Name: "普通-报表生成", Tier: "general", Replicas: 4,
			ImageMB: 600, Priority: 40, HasOtherRequests: true,
			LayerBaseMB: 40, TmpHeavy: true, LogMaxMB: 200, LogMaxFiles: 2,
			Phases: []Phase{{StartTick: 0, EndTick: -1, LayerRate: 0.1, LogRate: 0.4, TmpRate: 1.5}},
		},
		{
			ID: "notify-svc", Name: "普通-通知服务", Tier: "general", Replicas: 4,
			ImageMB: 300, Priority: 45,
			LayerBaseMB: 15, LogMaxMB: 0, // 日志不轮转，900 tick 累积约 10.8GB/实例
			Phases: []Phase{{StartTick: 0, EndTick: -1, LayerRate: 0.02, LogRate: 12.0}},
		},
		{
			ID: "config-agent", Name: "普通-配置代理", Tier: "general", Replicas: 8,
			ImageMB: 200, Priority: 50,
			LayerBaseMB: 10, LayerTtlTicks: 0, LogMaxMB: 100, LogMaxFiles: 2,
			Phases: []Phase{{StartTick: 0, EndTick: -1, LayerRate: 0.02, LogRate: 0.05}},
		},
		{
			ID: "search-worker", Name: "普通-检索Worker", Tier: "general", Replicas: 5,
			ImageMB: 900, Priority: 58,
			RequestMB: 2048, LimitMB: 6144,
			LayerBaseMB: 200, LayerTtlTicks: 200, LogMaxMB: 300, LogMaxFiles: 3,
			Phases: []Phase{{StartTick: 0, EndTick: -1, LayerRate: 1.6, LogRate: 0.5}},
		},
		{
			ID: "file-svc", Name: "普通-文件服务", Tier: "general", Replicas: 3,
			ImageMB: 500, Priority: 62,
			RequestMB:   1024,
			LayerBaseMB: 60, LayerTtlTicks: 400, LogMaxMB: 200, LogMaxFiles: 3,
			Phases: []Phase{{StartTick: 0, EndTick: -1, LayerRate: 0.3, LogRate: 0.3}},
		},
		{
			ID: "data-sync", Name: "普通-数据同步", Tier: "general", Replicas: 3,
			ImageMB: 550, Priority: 35,
			LayerBaseMB: 30, TmpHeavy: true, LogMaxMB: 200, LogMaxFiles: 2,
			Phases: []Phase{{StartTick: 0, EndTick: -1, LayerRate: 0.05, LogRate: 0.3, TmpRate: 0.9}},
		},
		{
			ID: "mobile-bff", Name: "普通-移动端BFF", Tier: "general", Replicas: 4,
			ImageMB: 480, Priority: 70,
			RequestMB: 1024, LimitMB: 2048,
			LayerBaseMB: 35, LayerTtlTicks: 300, LogMaxMB: 250, LogMaxFiles: 3,
			Phases: []Phase{{StartTick: 0, EndTick: -1, LayerRate: 0.1, LogRate: 0.7}},
		},
		{
			// 平时安静、促销窗口日志暴涨的服务
			ID: "promo-engine", Name: "普通-促销引擎", Tier: "general", Replicas: 3,
			ImageMB: 520, Priority: 52,
			LayerBaseMB: 25, LogMaxMB: 300, LogMaxFiles: 4,
			Phases: []Phase{
				{StartTick: 0, EndTick: 360, LayerRate: 0.05, LogRate: 0.2},
				{StartTick: 360, EndTick: 660, LayerRate: 0.1, LogRate: 2.5},
				{StartTick: 660, EndTick: -1, LayerRate: 0.05, LogRate: 0.2},
			},
		},

		// ---------------- 批处理层 ----------------
		{
			// ★ 事故源头：往可写层与临时目录狂写临时文件，没有任何存储请求/上限
			ID: "batch-burst", Name: "批处理-突发任务(事故源)", Tier: "batch", Replicas: 3,
			ImageMB: 1100, Priority: 10, HasOtherRequests: true, // 有 CPU 请求 → Burstable
			LayerBaseMB: 100, LayerTtlTicks: 800, TmpHeavy: true,
			LogMaxMB: 0, ColocateWith: "batch-etl",
			Phases: []Phase{
				{StartTick: 0, EndTick: 360, LayerRate: 0.5, LogRate: 0.2, TmpRate: 0.3},
				// 突发窗口 250 tick：可写层 250MB/tick、临时目录 130MB/tick，单容器突发约 95GB，
				// 配合同节点第二个大户，单轮 GC+BestEffort 驱逐后节点仍可能超阈值，压力向 Burstable 层蔓延
				{StartTick: 360, EndTick: 610, LayerRate: 250, LogRate: 0.5, TmpRate: 130},
				{StartTick: 610, EndTick: -1, LayerRate: 0, LogRate: 0.2, TmpRate: 0},
			},
		},
		{
			ID: "batch-etl", Name: "批处理-ETL", Tier: "batch", Replicas: 4,
			ImageMB: 1300, Priority: 20,
			LayerBaseMB: 150, LayerTtlTicks: 800, TmpHeavy: true, TmpCapMB: 12000,
			LogMaxMB: 200, LogMaxFiles: 2,
			// 与事故源同窗口进入高写入，作为第二个无 limit 大户叠加，单容器突发约 30GB
			Phases: []Phase{
				{StartTick: 0, EndTick: 360, LayerRate: 2.5, LogRate: 0.3, TmpRate: 2.0},
				{StartTick: 360, EndTick: 610, LayerRate: 80, LogRate: 0.3, TmpRate: 40},
				{StartTick: 610, EndTick: -1, LayerRate: 2.5, LogRate: 0.3, TmpRate: 2.0},
			},
		},
		{
			ID: "batch-report", Name: "批处理-报表批", Tier: "batch", Replicas: 3,
			ImageMB: 1000, Priority: 25, HasOtherRequests: true,
			LayerBaseMB: 120, LayerTtlTicks: 400, TmpHeavy: true, TmpCapMB: 2000,
			LogMaxMB: 200, LogMaxFiles: 2,
			Phases: []Phase{{StartTick: 0, EndTick: -1, LayerRate: 0.6, LogRate: 0.2, TmpRate: 0.8}},
		},
		{
			// 定时任务：窗口内集中写盘，带 TTL
			ID: "job-cron", Name: "批处理-定时作业", Tier: "batch", Replicas: 4,
			ImageMB: 800, Priority: 15,
			LayerBaseMB: 40, LayerTtlTicks: 300, TmpHeavy: true,
			LogMaxMB: 150, LogMaxFiles: 2,
			Phases: []Phase{
				{StartTick: 0, EndTick: 480, LayerRate: 0.05, LogRate: 0.1},
				{StartTick: 480, EndTick: 600, LayerRate: 8.0, LogRate: 0.3, TmpRate: 5.0},
				{StartTick: 600, EndTick: -1, LayerRate: 0.05, LogRate: 0.1},
			},
		},
		{
			ID: "ml-feature", Name: "批处理-特征工程", Tier: "batch", Replicas: 2,
			ImageMB: 2200, Priority: 30,
			RequestMB: 4096, LimitMB: 12288,
			LayerBaseMB: 500, LayerTtlTicks: 700, TmpHeavy: true, TmpCapMB: 8000,
			LogMaxMB: 400, LogMaxFiles: 3,
			Phases: []Phase{{StartTick: 0, EndTick: -1, LayerRate: 4.0, LogRate: 0.4, TmpRate: 3.0}},
		},

		// ---------------- 基础设施层 ----------------
		{
			ID: "log-collector", Name: "基础设施-日志采集", Tier: "infra", Replicas: 8,
			ImageMB: 400, Priority: 80,
			RequestMB: 512, LimitMB: 2048,
			LayerBaseMB: 20, LogMaxMB: 500, LogMaxFiles: 4,
			Phases: []Phase{{StartTick: 0, EndTick: -1, LayerRate: 0.05, LogRate: 4.0}},
		},
		{
			ID: "monitor-agent", Name: "基础设施-监控代理", Tier: "infra", Replicas: 8,
			ImageMB: 250, Priority: 75,
			LayerBaseMB: 10, LogMaxMB: 150, LogMaxFiles: 3,
			Phases: []Phase{{StartTick: 0, EndTick: -1, LayerRate: 0.01, LogRate: 0.4}},
		},
		{
			ID: "mesh-proxy", Name: "基础设施-服务网格", Tier: "infra", Replicas: 10,
			ImageMB: 300, Priority: 85, HasOtherRequests: true,
			LayerBaseMB: 8, LogMaxMB: 80, LogMaxFiles: 2,
			Phases: []Phase{{StartTick: 0, EndTick: -1, LayerRate: 0.01, LogRate: 0.1}},
		},
		{
			// 完全只读的服务：除镜像外零写盘
			ID: "readonly-catalog", Name: "基础设施-只读目录", Tier: "infra", Replicas: 4,
			ImageMB: 1500, Priority: 65,
			LayerBaseMB: 5, LogMaxMB: 50, LogMaxFiles: 1,
			Phases: []Phase{{StartTick: 0, EndTick: -1}},
		},
	}
}

// ProfileByID 按 ID 查画像。
func ProfileByID(profs []*Profile, id string) *Profile {
	for _, p := range profs {
		if p.ID == id {
			return p
		}
	}
	return nil
}

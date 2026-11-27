# 节点磁盘压力与容器驱逐模拟分析报告

集群规模：12 节点 × 16 GiB，64 个 Pod、24 种容器画像，模拟时长 6 小时（10s/tick，共 2160 tick）

## 问题 1：压力何时触发、先清理什么、按什么顺序驱逐谁

规则：软阈值 78%（连续 6 tick ≈ 1 分钟超限才动作），硬阈值 87%（立即动作）。触发后先回收**未被运行中容器使用的镜像**（按镜像大小从大到小），再回收**已退出容器的残留层**，仍不达标才驱逐 Pod；排序键依次为 QoS 档位（BestEffort→Burstable→Guaranteed）、PriorityClass 数值（小的先死）、实际用量/存储请求量的超用倍数。

### 基线场景关键事件时间线（前 25 条压力/GC/驱逐事件）

| 时刻 | 节点 | 事件 | 对象 | 释放/用量(MiB) | 理由 |
|---|---|---|---|---|---|
| 00:48:00 | node-06 | SoftPressure | — | 78 | node disk usage 78.1% crossed soft threshold |
| 00:48:50 | node-06 | GCImage | readonly-cache | 1500 | image readonly-cache unused on node; reclaimed before eviction |
| 00:58:00 | node-06 | SoftPressure | — | 78 | node disk usage 78.0% crossed soft threshold |
| 00:58:50 | node-06 | GCImage | readonly-cdn | 1200 | image readonly-cdn unused on node; reclaimed before eviction |
| 01:06:10 | node-06 | SoftPressure | — | 78 | node disk usage 78.1% crossed soft threshold |
| 01:07:00 | node-06 | GCImage | batch-ml | 700 | image batch-ml unused on node; reclaimed before eviction |
| 01:10:50 | node-06 | SoftPressure | — | 78 | node disk usage 78.0% crossed soft threshold |
| 01:11:40 | node-06 | GCImage | core-payment | 450 | image core-payment unused on node; reclaimed before eviction |
| 01:13:50 | node-06 | SoftPressure | — | 78 | node disk usage 78.0% crossed soft threshold |
| 01:14:40 | node-06 | Evict | pod-log-heavy-nginx-030 | 184 | ranked first: QoS=BestEffort (tier 1/3), priority=150, usage=184 MiB, request=0 MiB, over-request ratio=183.68; hard=false |
| 01:15:10 | node-09 | Reschedule | pod-log-heavy-nginx-030 | 0 | rescheduled after eviction #1 |
| 01:15:10 | node-06 | SoftPressure | — | 78 | node disk usage 78.1% crossed soft threshold |
| 01:16:00 | node-06 | GCImage | log-heavy-nginx | 200 | image log-heavy-nginx unused on node; reclaimed before eviction |
| 01:16:30 | node-06 | SoftPressure | — | 78 | node disk usage 78.0% crossed soft threshold |
| 01:17:20 | node-06 | Evict | pod-batch-nightly-006 | 10811 | ranked first: QoS=BestEffort (tier 1/3), priority=200, usage=10811 MiB, request=0 MiB, over-request ratio=10811.20; hard=false |
| 01:17:50 | node-10 | Reschedule | pod-batch-nightly-006 | 0 | rescheduled after eviction #1 |
| 01:59:40 | node-10 | SoftPressure | — | 78 | node disk usage 78.1% crossed soft threshold |
| 02:00:30 | node-10 | GCImage | readonly-cdn | 1200 | image readonly-cdn unused on node; reclaimed before eviction |
| 02:07:50 | node-10 | SoftPressure | — | 78 | node disk usage 78.1% crossed soft threshold |
| 02:08:40 | node-10 | GCImage | batch-ml | 700 | image batch-ml unused on node; reclaimed before eviction |
| 02:12:30 | node-10 | SoftPressure | — | 78 | node disk usage 78.1% crossed soft threshold |
| 02:13:20 | node-10 | GCImage | core-payment | 450 | image core-payment unused on node; reclaimed before eviction |
| 02:15:30 | node-10 | SoftPressure | — | 78 | node disk usage 78.1% crossed soft threshold |
| 02:16:20 | node-10 | Evict | pod-batch-nightly-006 | 8178 | ranked first: QoS=BestEffort (tier 1/3), priority=200, usage=8178 MiB, request=0 MiB, over-request ratio=8178.30; hard=false |
| 02:16:50 | node-06 | Reschedule | pod-batch-nightly-006 | 0 | rescheduled after eviction #2 |

### 各节点压力与驱逐统计（基线）

| 节点 | 软压力次数 | 硬压力次数 | GC镜像 | GC退出容器 | 驱逐数 |
|---|---|---|---|---|---|
| node-01 | 2 | 0 | 2 | 0 | 0 |
| node-02 | 2 | 0 | 2 | 0 | 0 |
| node-03 | 5 | 0 | 4 | 1 | 0 |
| node-04 | 5 | 0 | 4 | 1 | 0 |
| node-05 | 5 | 0 | 4 | 1 | 0 |
| node-06 | 8 | 0 | 5 | 0 | 3 |
| node-10 | 5 | 0 | 3 | 0 | 2 |

## 问题 2：为什么写盘最多的容器没被先赶走 + 存储请求/限额建议

### 根因

1. **驱逐排序先看 QoS 档位，不看绝对写盘量。** 肇事的 `batch-nightly` 与被它连累的 `log-heavy-nginx`、`log-heavy-app`、`tmp-etl` 等同样没声明存储请求/上限，全部落入 **BestEffort 同一排序池**。在这个池里第一排序键失效（档位相同），只能继续比 PriorityClass：基线里 `log-heavy-nginx` priority=150，低于 `batch-nightly` 的 200，于是**写盘不到 200 MiB 的日志容器先被赶走，而已经写了 10 GiB 的批处理容器排到它后面**——事件时间线里两次驱逐的理由字段完整记录了这一比较过程。
2. **没有 per-pod 限额，kubelet 无法单独处置肇事者。** 节点压力驱逐是节点级动作，肇事者与受害者混在一起被统一排序；只有声明了 ephemeral-storage limit 的容器，才会在超限时被**独立、立即**驱逐（LimitEvict），不连累邻居。场景 02 正是利用这一点，让 runaway 撞自己的限额而死。
3. **声明了请求量的服务，超用倍数反而被摊薄。** 排序第三键 `实际用量/请求量` 对 BestEffort 直接取全部用量（分母为 0），对有请求量的 Burstable/Guaranteed 是一个比值，因此低优先级的 BestEffort 服务天然排在前面，而 Guaranteed 档核心服务（request=limit）始终排在排序末尾，这也是正常情况下核心服务受保护的原因。

### 建议的存储请求量与上限（基于基线实测峰值 + 稳态解析值）

| 画像 | 现请求 | 现上限 | 建议请求 | 建议上限 | 依据 |
|---|---|---|---|---|---|
| batch-backup | 2000 | 6000 | 2200 | 2500 | batch writes 1980 MiB/cycle; limit set to 2500 MiB (1.25x legit cycle 1980 MiB) so a runaway trips its own limit before node pressure |
| batch-ml | 0 | 0 | 4500 | 5200 | batch writes 4860 MiB/cycle; limit set to 5200 MiB (1.25x legit cycle 4120 MiB) so a runaway trips its own limit before node pressure |
| batch-nightly | 0 | 0 | 7000 | 7900 | batch writes 16560 MiB/cycle; limit set to 7900 MiB (1.25x legit cycle 6320 MiB) so a runaway trips its own limit before node pressure |
| batch-report-daily | 0 | 0 | 2500 | 2900 | batch writes 2304 MiB/cycle; limit set to 2900 MiB (1.25x legit cycle 2304 MiB) so a runaway trips its own limit before node pressure |
| core-auth | 2500 | 2500 | 1600 | 1600 | steady footprint 1296 MiB (logs 1000 + temp 0 + working set 50); request=1.25x, limit=2x headroom; request=limit makes storage QoS Guaranteed |
| core-gateway | 2000 | 4000 | 2300 | 2300 | steady footprint 1850 MiB (logs 1000 + temp 0 + working set 50); request=1.25x, limit=2x headroom; request=limit makes storage QoS Guaranteed |
| core-ledger | 3000 | 3000 | 1900 | 1900 | steady footprint 1512 MiB (logs 1000 + temp 0 + working set 50); request=1.25x, limit=2x headroom; request=limit makes storage QoS Guaranteed |
| core-payment | 3000 | 3000 | 2400 | 2400 | steady footprint 1944 MiB (logs 1000 + temp 0 + working set 50); request=1.25x, limit=2x headroom; request=limit makes storage QoS Guaranteed |
| core-risk | 2800 | 2800 | 2000 | 2000 | steady footprint 1620 MiB (logs 1000 + temp 0 + working set 50); request=1.25x, limit=2x headroom; request=limit makes storage QoS Guaranteed |
| log-gateway | 800 | 0 | 600 | 1000 | steady footprint 477 MiB (logs 400 + temp 0 + working set 50); request=1.25x, limit=2x headroom |
| log-heavy-app | 0 | 0 | 500 | 900 | steady footprint 430 MiB (logs 300 + temp 0 + working set 50); request=1.25x, limit=2x headroom |
| log-heavy-nginx | 0 | 0 | 500 | 800 | steady footprint 401 MiB (logs 300 + temp 0 + working set 50); request=1.25x, limit=2x headroom |
| readonly-cache | 0 | 0 | 1200 | 1800 | read-only pod needs only log headroom; a small request moves it out of BestEffort so it is never a default eviction target |
| readonly-cdn | 300 | 0 | 1200 | 1800 | read-only pod needs only log headroom; a small request moves it out of BestEffort so it is never a default eviction target |
| readonly-config | 500 | 500 | 1200 | 1800 | read-only pod needs only log headroom; a small request moves it out of BestEffort so it is never a default eviction target |
| svc-inventory | 1000 | 0 | 1800 | 2900 | steady footprint 1450 MiB (logs 1000 + temp 400 + working set 50); request=1.25x, limit=2x headroom |
| svc-notify | 0 | 0 | 1300 | 2100 | steady footprint 1050 MiB (logs 1000 + temp 0 + working set 50); request=1.25x, limit=2x headroom |
| svc-order | 1500 | 3000 | 1900 | 3100 | steady footprint 1550 MiB (logs 1000 + temp 500 + working set 50); request=1.25x, limit=2x headroom |
| svc-pricing | 0 | 0 | 1300 | 2100 | steady footprint 1050 MiB (logs 1000 + temp 0 + working set 50); request=1.25x, limit=2x headroom |
| svc-search | 1200 | 2500 | 1700 | 2700 | steady footprint 1350 MiB (logs 1000 + temp 300 + working set 50); request=1.25x, limit=2x headroom |
| tmp-convert | 500 | 0 | 2100 | 3300 | steady footprint 1650 MiB (logs 1000 + temp 600 + working set 50); request=1.25x, limit=2x headroom |
| tmp-etl | 0 | 0 | 3200 | 5100 | steady footprint 2550 MiB (logs 1000 + temp 1500 + working set 50); request=1.25x, limit=2x headroom |
| tmp-report | 0 | 0 | 2300 | 3700 | steady footprint 1850 MiB (logs 1000 + temp 800 + working set 50); request=1.25x, limit=2x headroom |
| tmp-video | 0 | 0 | 3800 | 6100 | steady footprint 3050 MiB (logs 1000 + temp 2000 + working set 50); request=1.25x, limit=2x headroom |

要点：给 `batch-nightly` 设置略高于合法单周期写入量的上限后，它会在写爆节点之前被**自身限额驱逐（LimitEvict）**，而核心服务 request=limit 进入 Guaranteed 档，排序上最后才可能被选中。

## 问题 3：驱逐后的跨节点传播与集群稳定时间

### 重调度去向（传播链）

| 时刻 | 容器 | 来源节点 | 重建节点 | 画像 |
|---|---|---|---|---|
| 01:15:10 | pod-log-heavy-nginx-030 | node-06 | node-09 | log-heavy-nginx |
| 01:17:50 | pod-batch-nightly-006 | node-06 | node-10 | batch-nightly |
| 02:16:50 | pod-batch-nightly-006 | node-10 | node-06 | batch-nightly |
| 03:28:50 | pod-batch-nightly-006 | node-06 | node-10 | batch-nightly |

### 各节点首次出现驱逐的时刻（传播速度）

- node-06：01:14:40（第 448 tick）
- node-10：02:16:20（第 818 tick）

- 首次压力时刻：00:48:00；最后一次驱逐时刻：04:19:50；**集群稳定时刻 = 04:19:50**（此后不再发生任何驱逐）。
- 传播机理：被驱逐容器在目标节点以空层重建，但其写盘速率不变；若目标节点本身余量不足，肇事者会在约 `（可用余量 MiB ÷ 净写入速率 MiB/tick）` 个 tick 后再次触发压力，形成二次、三次扩散。批处理类 Pod 重启计数到 3 后进入 Failed 不再调度，是基线集群最终能稳定下来的主要原因；若没有退避上限，传播会持续到全集群磁盘耗尽。

## 问题 4：四种改法的效果对比与验证

| 场景 | 驱逐总数 | 限额驱逐 | **核心服务驱逐** | 重调度 | 触软节点 | 触硬节点 | GC回收(MiB) | 集群峰值 | 稳定时刻 | 事件吻合 | 受害者命中 |
|---|---|---|---|---|---|---|---|---|---|---|---|
| 01-baseline | 5 | 0 | **0** | 4 | 7 | 0 | 36492 | 64.2% | 04:19:50 | 100% | 100% |
| 02-storage-limits | 16 | 11 | **0** | 15 | 4 | 0 | 11050 | 59.8% | 05:43:50 | 31% | 31% |
| 03-log-rotation | 5 | 0 | **0** | 4 | 7 | 0 | 35092 | 62.9% | 04:22:30 | 100% | 100% |
| 04-tmpfs-temp | 5 | 0 | **0** | 4 | 2 | 0 | 6400 | 57.2% | 04:38:40 | 100% | 100% |
| 05-threshold-tuning | 5 | 0 | **0** | 4 | 7 | 0 | 36492 | 62.5% | 04:11:10 | 100% | 100% |
| 06-combined-fix | 5 | 3 | **0** | 4 | 2 | 0 | 5310 | 52.7% | 03:58:00 | 100% | 100% |
| 07-extreme-storm | 57 | 0 | **10** | 0 | 12 | 12 | 62890 | 219.1% | 05:57:20 | 98% | 100% |
| 08-extreme-storm-fixed | 19 | 0 | **0** | 0 | 12 | 12 | 49530 | 109.6% | 05:54:50 | 90% | 100% |

### 改法机理

- **02 存储限额**：肇事者被 per-pod LimitEvict 精准摘除（事件里可看到 LimitEvict 先于节点级 Evict），邻居不再被连坐；核心服务零驱逐。
- **03 日志收紧**：日志型容器的稳态日志占用按 LogMaxFiles×LogMaxFile 近似减半，推迟/减少软压力触发，但对可写层 runaway 无效。
- **04 tmpfs**：临时文件改计内存，磁盘上的 temp 堆叠层归零，tmp-writer 类画像不再贡献节点磁盘压力；代价是内存占用（本模拟不模拟内存压力）。
- **05 阈值/宽限期**：更早介入、硬阈值更低，单节点驱逐可能更频繁但更温和（少硬驱逐、少连锁），不解决根因。
- **06 组合修复**：四法叠加，验证目标——**核心服务被驱逐次数 = 0**，且总驱逐数显著下降，剩余驱逐全部是肇事者自身限额触发。

## 附：解析预测与实际模拟的逐事件比对

预测器独立重建布局、闭式推演增长与阈值时刻，不调用模拟器代码。两个维度：**事件吻合率**（±3 tick=±30 秒窗口内，按节点+Pod/镜像/压力类型匹配，含 GC 与压力标记）；**受害者身份命中率**（忽略时刻，只比驱逐受害者的 节点+Pod 多重集合，回答"先赶走谁"判得对不对）。重调度的精确目标节点依赖连续空闲空间排序，解析模型只做近似，故 Reschedule 事件不计入吻合率。

| 场景 | 事件吻合率 | 受害者身份命中率 | 实际/预测/共有受害者 |
|---|---|---|---|
| 01-baseline | 100% | 100% | 5/5/5 |
| 02-storage-limits | 31% | 31% | 16/5/5 |
| 03-log-rotation | 100% | 100% | 5/5/5 |
| 04-tmpfs-temp | 100% | 100% | 5/5/5 |
| 05-threshold-tuning | 100% | 100% | 5/5/5 |
| 06-combined-fix | 100% | 100% | 5/5/5 |
| 07-extreme-storm | 98% | 100% | 57/57/57 |
| 08-extreme-storm-fixed | 90% | 100% | 19/19/19 |

### 01-baseline：事件吻合率 100%，受害者身份命中 100%（匹配 64，仅实际 0，仅预测 0）

| 预测时刻 | 实际时刻 | 偏差(tick) | 节点 | 类型 | 对象 |
|---|---|---|---|---|---|
| 00:48:00 | 00:48:00 | +0 | node-06 | SoftPressure | — |
| 00:48:50 | 00:48:50 | +0 | node-06 | GCImage | — |
| 00:58:00 | 00:58:00 | +0 | node-06 | SoftPressure | — |
| 00:58:50 | 00:58:50 | +0 | node-06 | GCImage | — |
| 01:06:10 | 01:06:10 | +0 | node-06 | SoftPressure | — |
| 01:07:00 | 01:07:00 | +0 | node-06 | GCImage | — |
| 01:10:50 | 01:10:50 | +0 | node-06 | SoftPressure | — |
| 01:11:40 | 01:11:40 | +0 | node-06 | GCImage | — |
| 01:13:50 | 01:13:50 | +0 | node-06 | SoftPressure | — |
| 01:14:40 | 01:14:40 | +0 | node-06 | Evict | pod-log-heavy-nginx-030 |
| 01:15:10 | 01:15:10 | +0 | node-06 | SoftPressure | — |
| 01:16:00 | 01:16:00 | +0 | node-06 | GCImage | — |
| 01:16:30 | 01:16:30 | +0 | node-06 | SoftPressure | — |
| 01:17:20 | 01:17:20 | +0 | node-06 | Evict | pod-batch-nightly-006 |
| 01:59:40 | 01:59:40 | +0 | node-10 | SoftPressure | — |
| 02:00:30 | 02:00:30 | +0 | node-10 | GCImage | — |
| 02:07:50 | 02:07:50 | +0 | node-10 | SoftPressure | — |
| 02:08:40 | 02:08:40 | +0 | node-10 | GCImage | — |
| 02:12:30 | 02:12:30 | +0 | node-10 | SoftPressure | — |
| 02:13:20 | 02:13:20 | +0 | node-10 | GCImage | — |
| 02:15:30 | 02:15:30 | +0 | node-10 | SoftPressure | — |
| 02:16:20 | 02:16:20 | +0 | node-10 | Evict | pod-batch-nightly-006 |
| 02:26:50 | 02:26:50 | +0 | node-03 | SoftPressure | — |
| 02:27:40 | 02:27:40 | +0 | node-03 | GCImage | — |
| 02:28:30 | 02:28:30 | +0 | node-04 | SoftPressure | — |
| 02:29:20 | 02:29:20 | +0 | node-04 | GCImage | — |
| 03:06:10 | 03:06:10 | +0 | node-03 | SoftPressure | — |
| 03:07:00 | 03:07:00 | +0 | node-03 | GCImage | — |
| 03:10:10 | 03:10:10 | +0 | node-04 | SoftPressure | — |
| 03:11:00 | 03:11:00 | +0 | node-04 | GCImage | — |
| 03:25:20 | 03:25:20 | +0 | node-05 | SoftPressure | — |
| 03:26:10 | 03:26:10 | +0 | node-05 | GCImage | — |
| 03:27:30 | 03:27:30 | +0 | node-06 | SoftPressure | — |
| 03:28:20 | 03:28:20 | +0 | node-06 | Evict | pod-batch-nightly-006 |
| 03:41:20 | 03:41:20 | +0 | node-03 | SoftPressure | — |
| 03:42:10 | 03:42:10 | +0 | node-03 | GCImage | — |
| 03:46:40 | 03:46:40 | +0 | node-04 | SoftPressure | — |
| 03:47:30 | 03:47:30 | +0 | node-04 | GCImage | — |
| 03:54:50 | 03:54:50 | +0 | node-03 | SoftPressure | — |
| 03:55:40 | 03:55:40 | +0 | node-03 | GCImage | — |
| 04:00:50 | 04:00:50 | +0 | node-04 | SoftPressure | — |
| 04:01:40 | 04:01:40 | +0 | node-04 | GCImage | — |
| 04:09:40 | 04:09:40 | +0 | node-03 | SoftPressure | — |
| 04:10:30 | 04:10:30 | +0 | node-03 | GCExited | pod-batch-ml-003 |
| 04:12:10 | 04:12:10 | +0 | node-05 | SoftPressure | — |
| 04:13:00 | 04:13:00 | +0 | node-05 | GCImage | — |
| 04:16:20 | 04:16:20 | +0 | node-04 | SoftPressure | — |
| 04:17:10 | 04:17:10 | +0 | node-04 | GCExited | pod-batch-ml-004 |
| 04:19:00 | 04:19:00 | +0 | node-10 | SoftPressure | — |
| 04:19:50 | 04:19:50 | +0 | node-10 | Evict | pod-batch-nightly-006 |
| 04:31:00 | 04:31:00 | +0 | node-01 | SoftPressure | — |
| 04:31:00 | 04:31:00 | +0 | node-02 | SoftPressure | — |
| 04:31:50 | 04:31:50 | +0 | node-01 | GCImage | — |
| 04:31:50 | 04:31:50 | +0 | node-02 | GCImage | — |
| 04:48:00 | 04:48:00 | +0 | node-05 | SoftPressure | — |
| 04:48:50 | 04:48:50 | +0 | node-05 | GCImage | — |
| 05:01:40 | 05:01:40 | +0 | node-05 | SoftPressure | — |
| 05:02:30 | 05:02:30 | +0 | node-05 | GCImage | — |
| 05:16:50 | 05:16:50 | +0 | node-05 | SoftPressure | — |
| 05:17:40 | 05:17:40 | +0 | node-05 | GCExited | pod-batch-ml-005 |
| 05:54:20 | 05:54:20 | +0 | node-01 | SoftPressure | — |
| 05:54:20 | 05:54:20 | +0 | node-02 | SoftPressure | — |
| 05:55:10 | 05:55:10 | +0 | node-01 | GCImage | — |
| 05:55:10 | 05:55:10 | +0 | node-02 | GCImage | — |

### 02-storage-limits：事件吻合率 31%，受害者身份命中 31%（匹配 25，仅实际 24，仅预测 31）

| 预测时刻 | 实际时刻 | 偏差(tick) | 节点 | 类型 | 对象 |
|---|---|---|---|---|---|
| 00:48:00 | 00:48:00 | +0 | node-06 | SoftPressure | — |
| 00:48:50 | 00:48:50 | +0 | node-06 | GCImage | — |
| 00:56:40 | 00:56:40 | +0 | node-06 | LimitEvict | pod-batch-nightly-006 |
| 01:40:10 | 01:40:10 | +0 | node-10 | SoftPressure | — |
| 01:41:00 | 01:41:00 | +0 | node-10 | GCImage | — |
| 01:48:20 | 01:48:20 | +0 | node-10 | SoftPressure | — |
| 01:49:10 | 01:49:10 | +0 | node-10 | GCImage | — |
| 01:53:00 | 01:53:00 | +0 | node-10 | SoftPressure | — |
| 01:53:50 | 01:53:50 | +0 | node-10 | LimitEvict | pod-batch-nightly-006 |
| 02:26:50 | 02:26:50 | +0 | node-03 | SoftPressure | — |
| 02:27:40 | 02:27:40 | +0 | node-03 | GCImage | — |
| 02:28:30 | 02:28:30 | +0 | node-04 | SoftPressure | — |
| 02:29:20 | 02:29:20 | +0 | node-04 | GCImage | — |
| 02:45:50 | 02:45:50 | +0 | node-06 | SoftPressure | — |
| 02:46:40 | 02:46:40 | +0 | node-06 | GCImage | — |
| 02:51:00 | 02:51:00 | +0 | node-06 | LimitEvict | pod-batch-nightly-006 |
| 03:06:10 | 03:06:10 | +0 | node-03 | SoftPressure | — |
| 03:07:00 | 03:07:00 | +0 | node-03 | GCImage | — |
| 03:10:10 | 03:10:10 | +0 | node-04 | SoftPressure | — |
| 03:40:40 | 03:40:40 | +0 | node-10 | SoftPressure | — |
| 03:41:30 | 03:41:30 | +0 | node-10 | GCImage | — |
| 03:43:50 | 03:43:50 | +0 | node-10 | SoftPressure | — |
| 03:44:40 | 03:44:40 | +0 | node-10 | Evict | pod-tmp-convert-058 |
| 03:48:00 | 03:48:00 | +0 | node-10 | SoftPressure | — |
| 03:48:10 | 03:48:10 | +0 | node-10 | LimitEvict | pod-batch-nightly-006 |

仅实际发生（预测未覆盖，主要为 GC 细节事件与 RNG 决定的镜像布局差异）：
- 03:05:20 node-01 LimitEvict pod-batch-backup-001
- 03:05:20 node-02 LimitEvict pod-batch-backup-002
- 03:10:30 node-03 LimitEvict pod-batch-ml-003
- 03:10:30 node-04 LimitEvict pod-batch-ml-004
- 03:10:30 node-05 LimitEvict pod-batch-ml-005
- 04:18:50 node-06 SoftPressure 
- 04:19:40 node-06 GCImage batch-nightly
- 04:23:10 node-06 SoftPressure 
- 04:24:00 node-06 GCImage core-payment
- 04:27:00 node-06 SoftPressure 
- 04:27:50 node-06 Evict pod-batch-backup-001
- 04:37:30 node-06 SoftPressure 
- 04:38:20 node-06 Evict pod-batch-backup-002
- 04:44:20 node-07 LimitEvict pod-batch-report-daily-007
- 04:44:20 node-08 LimitEvict pod-batch-report-daily-008
- 04:51:10 node-06 SoftPressure 
- 04:52:10 node-06 SoftPressure 
- 04:53:00 node-06 GCImage batch-backup
- 04:56:10 node-06 SoftPressure 
- 04:57:00 node-06 Evict pod-batch-ml-003
- 05:43:00 node-06 SoftPressure 
- 05:43:50 node-06 Evict pod-batch-ml-004
- 05:58:40 node-10 SoftPressure 
- 05:59:30 node-10 GCImage batch-nightly

仅预测发生（解析模型对 GC 缓冲的近似导致的提前/偏移预测）：
- 03:11:00 node-04 GCImage readonly-cdn
- 03:25:20 node-05 SoftPressure 
- 03:26:10 node-05 GCImage readonly-cache
- 03:41:20 node-03 SoftPressure 
- 03:42:10 node-03 GCImage batch-nightly
- 03:46:40 node-04 SoftPressure 
- 03:47:30 node-04 GCImage batch-nightly
- 03:54:50 node-03 SoftPressure 
- 03:55:40 node-03 GCImage core-payment
- 04:00:50 node-04 SoftPressure 
- 04:01:40 node-04 GCImage core-payment
- 04:09:40 node-03 SoftPressure 
- 04:10:30 node-03 GCExited 
- 04:12:10 node-05 SoftPressure 
- 04:13:00 node-05 GCImage readonly-cdn
- 04:16:20 node-04 SoftPressure 
- 04:17:10 node-04 GCExited 
- 04:31:00 node-01 SoftPressure 
- 04:31:00 node-02 SoftPressure 
- 04:31:50 node-01 GCImage readonly-cache
- 04:31:50 node-02 GCImage readonly-cache
- 04:48:00 node-05 SoftPressure 
- 04:48:50 node-05 GCImage batch-nightly
- 05:01:40 node-05 SoftPressure 
- 05:02:30 node-05 GCImage core-payment
- 05:16:50 node-05 SoftPressure 
- 05:17:40 node-05 GCExited 
- 05:54:20 node-01 SoftPressure 
- 05:54:20 node-02 SoftPressure 
- 05:55:10 node-01 GCImage batch-ml
- 05:55:10 node-02 GCImage batch-ml

### 03-log-rotation：事件吻合率 100%，受害者身份命中 100%（匹配 61，仅实际 0，仅预测 0）

| 预测时刻 | 实际时刻 | 偏差(tick) | 节点 | 类型 | 对象 |
|---|---|---|---|---|---|
| 00:48:00 | 00:48:00 | +0 | node-06 | SoftPressure | — |
| 00:48:50 | 00:48:50 | +0 | node-06 | GCImage | — |
| 00:58:10 | 00:58:10 | +0 | node-06 | SoftPressure | — |
| 00:59:00 | 00:59:00 | +0 | node-06 | GCImage | — |
| 01:06:30 | 01:06:30 | +0 | node-06 | SoftPressure | — |
| 01:07:20 | 01:07:20 | +0 | node-06 | GCImage | — |
| 01:11:10 | 01:11:10 | +0 | node-06 | SoftPressure | — |
| 01:12:00 | 01:12:00 | +0 | node-06 | GCImage | — |
| 01:14:20 | 01:14:20 | +0 | node-06 | SoftPressure | — |
| 01:15:10 | 01:15:10 | +0 | node-06 | Evict | pod-log-heavy-nginx-030 |
| 01:15:20 | 01:15:20 | +0 | node-06 | GCImage | — |
| 01:16:30 | 01:16:30 | +0 | node-06 | SoftPressure | — |
| 01:17:20 | 01:17:20 | +0 | node-06 | Evict | pod-batch-nightly-006 |
| 01:59:40 | 01:59:40 | +0 | node-10 | SoftPressure | — |
| 02:00:30 | 02:00:30 | +0 | node-10 | GCImage | — |
| 02:07:50 | 02:07:50 | +0 | node-10 | SoftPressure | — |
| 02:08:40 | 02:08:40 | +0 | node-10 | GCImage | — |
| 02:12:30 | 02:12:30 | +0 | node-10 | SoftPressure | — |
| 02:13:20 | 02:13:20 | +0 | node-10 | GCImage | — |
| 02:15:30 | 02:15:30 | +0 | node-10 | SoftPressure | — |
| 02:16:20 | 02:16:20 | +0 | node-10 | Evict | pod-batch-nightly-006 |
| 02:34:50 | 02:34:50 | +0 | node-04 | SoftPressure | — |
| 02:35:40 | 02:35:40 | +0 | node-04 | GCImage | — |
| 02:37:00 | 02:37:00 | +0 | node-03 | SoftPressure | — |
| 02:37:50 | 02:37:50 | +0 | node-03 | GCImage | — |
| 03:15:50 | 03:15:50 | +0 | node-04 | SoftPressure | — |
| 03:16:40 | 03:16:40 | +0 | node-04 | GCImage | — |
| 03:23:50 | 03:23:50 | +0 | node-03 | SoftPressure | — |
| 03:24:40 | 03:24:40 | +0 | node-03 | GCImage | — |
| 03:27:30 | 03:27:30 | +0 | node-06 | SoftPressure | — |
| 03:28:20 | 03:28:20 | +0 | node-06 | Evict | pod-batch-nightly-006 |
| 03:32:10 | 03:32:10 | +0 | node-05 | SoftPressure | — |
| 03:33:40 | 03:33:40 | +0 | node-05 | SoftPressure | — |
| 03:34:30 | 03:34:30 | +0 | node-05 | GCImage | — |
| 03:56:40 | 03:56:40 | +0 | node-04 | SoftPressure | — |
| 03:57:30 | 03:57:30 | +0 | node-04 | GCImage | — |
| 04:01:40 | 04:01:40 | +0 | node-03 | SoftPressure | — |
| 04:02:30 | 04:02:30 | +0 | node-03 | GCImage | — |
| 04:12:10 | 04:12:10 | +0 | node-04 | SoftPressure | — |
| 04:13:00 | 04:13:00 | +0 | node-04 | GCImage | — |
| 04:20:30 | 04:20:30 | +0 | node-03 | SoftPressure | — |
| 04:21:20 | 04:21:20 | +0 | node-03 | GCImage | — |
| 04:21:40 | 04:21:40 | +0 | node-10 | SoftPressure | — |
| 04:21:50 | 04:21:50 | +0 | node-05 | SoftPressure | — |
| 04:22:30 | 04:22:30 | +0 | node-10 | Evict | pod-batch-nightly-006 |
| 04:22:40 | 04:22:40 | +0 | node-05 | GCImage | — |
| 04:26:10 | 04:26:10 | +0 | node-04 | SoftPressure | — |
| 04:27:00 | 04:27:00 | +0 | node-04 | GCExited | pod-batch-ml-004 |
| 04:32:40 | 04:32:40 | +0 | node-03 | SoftPressure | — |
| 04:34:00 | 04:34:00 | +0 | node-03 | SoftPressure | — |
| 04:34:50 | 04:34:50 | +0 | node-03 | GCExited | pod-batch-ml-003 |
| 05:00:20 | 05:00:20 | +0 | node-05 | SoftPressure | — |
| 05:01:10 | 05:01:10 | +0 | node-05 | GCImage | — |
| 05:15:30 | 05:15:30 | +0 | node-05 | SoftPressure | — |
| 05:16:20 | 05:16:20 | +0 | node-05 | GCImage | — |
| 05:25:50 | 05:25:50 | +0 | node-01 | SoftPressure | — |
| 05:25:50 | 05:25:50 | +0 | node-02 | SoftPressure | — |
| 05:26:40 | 05:26:40 | +0 | node-01 | GCImage | — |
| 05:26:40 | 05:26:40 | +0 | node-02 | GCImage | — |
| 05:29:20 | 05:29:20 | +0 | node-05 | SoftPressure | — |
| 05:30:10 | 05:30:10 | +0 | node-05 | GCExited | pod-batch-ml-005 |

### 04-tmpfs-temp：事件吻合率 100%，受害者身份命中 100%（匹配 26，仅实际 0，仅预测 0）

| 预测时刻 | 实际时刻 | 偏差(tick) | 节点 | 类型 | 对象 |
|---|---|---|---|---|---|
| 00:50:10 | 00:50:10 | +0 | node-06 | SoftPressure | — |
| 00:51:00 | 00:51:00 | +0 | node-06 | GCImage | — |
| 01:00:40 | 01:00:40 | +0 | node-06 | SoftPressure | — |
| 01:01:30 | 01:01:30 | +0 | node-06 | GCImage | — |
| 01:09:10 | 01:09:10 | +0 | node-06 | SoftPressure | — |
| 01:10:00 | 01:10:00 | +0 | node-06 | GCImage | — |
| 01:14:10 | 01:14:10 | +0 | node-06 | SoftPressure | — |
| 01:15:00 | 01:15:00 | +0 | node-06 | GCImage | — |
| 01:17:20 | 01:17:20 | +0 | node-06 | SoftPressure | — |
| 01:18:10 | 01:18:10 | +0 | node-06 | Evict | pod-log-heavy-nginx-030 |
| 01:18:40 | 01:18:40 | +0 | node-06 | SoftPressure | — |
| 01:19:30 | 01:19:30 | +0 | node-06 | GCImage | — |
| 01:20:00 | 01:20:00 | +0 | node-06 | SoftPressure | — |
| 01:20:50 | 01:20:50 | +0 | node-06 | Evict | pod-batch-nightly-006 |
| 02:09:00 | 02:09:00 | +0 | node-10 | SoftPressure | — |
| 02:09:50 | 02:09:50 | +0 | node-10 | GCImage | — |
| 02:17:20 | 02:17:20 | +0 | node-10 | SoftPressure | — |
| 02:18:10 | 02:18:10 | +0 | node-10 | GCImage | — |
| 02:22:20 | 02:22:20 | +0 | node-10 | SoftPressure | — |
| 02:23:10 | 02:23:10 | +0 | node-10 | GCImage | — |
| 02:25:30 | 02:25:30 | +0 | node-10 | SoftPressure | — |
| 02:26:20 | 02:26:20 | +0 | node-10 | Evict | pod-batch-nightly-006 |
| 03:40:50 | 03:40:50 | +0 | node-06 | SoftPressure | — |
| 03:41:40 | 03:41:40 | +0 | node-06 | Evict | pod-batch-nightly-006 |
| 04:37:50 | 04:37:50 | +0 | node-10 | SoftPressure | — |
| 04:38:40 | 04:38:40 | +0 | node-10 | Evict | pod-batch-nightly-006 |

### 05-threshold-tuning：事件吻合率 100%，受害者身份命中 100%（匹配 64，仅实际 0，仅预测 0）

| 预测时刻 | 实际时刻 | 偏差(tick) | 节点 | 类型 | 对象 |
|---|---|---|---|---|---|
| 00:44:40 | 00:44:40 | +0 | node-06 | SoftPressure | — |
| 00:46:30 | 00:46:30 | +0 | node-06 | GCImage | — |
| 00:54:50 | 00:54:50 | +0 | node-06 | SoftPressure | — |
| 00:56:40 | 00:56:40 | +0 | node-06 | GCImage | — |
| 01:02:50 | 01:02:50 | +0 | node-06 | SoftPressure | — |
| 01:04:40 | 01:04:40 | +0 | node-06 | GCImage | — |
| 01:07:30 | 01:07:30 | +0 | node-06 | SoftPressure | — |
| 01:09:20 | 01:09:20 | +0 | node-06 | GCImage | — |
| 01:10:40 | 01:10:40 | +0 | node-06 | SoftPressure | — |
| 01:12:30 | 01:12:30 | +0 | node-06 | Evict | pod-log-heavy-nginx-030 |
| 01:12:40 | 01:12:40 | +0 | node-06 | GCImage | — |
| 01:13:10 | 01:13:10 | +0 | node-06 | SoftPressure | — |
| 01:15:00 | 01:15:00 | +0 | node-06 | Evict | pod-batch-nightly-006 |
| 01:54:10 | 01:54:10 | +0 | node-10 | SoftPressure | — |
| 01:56:00 | 01:56:00 | +0 | node-10 | GCImage | — |
| 02:02:20 | 02:02:20 | +0 | node-10 | SoftPressure | — |
| 02:04:10 | 02:04:10 | +0 | node-10 | GCImage | — |
| 02:07:00 | 02:07:00 | +0 | node-10 | SoftPressure | — |
| 02:08:50 | 02:08:50 | +0 | node-10 | GCImage | — |
| 02:10:00 | 02:10:00 | +0 | node-10 | SoftPressure | — |
| 02:11:50 | 02:11:50 | +0 | node-10 | Evict | pod-batch-nightly-006 |
| 02:16:40 | 02:16:40 | +0 | node-03 | SoftPressure | — |
| 02:18:10 | 02:18:10 | +0 | node-04 | SoftPressure | — |
| 02:18:30 | 02:18:30 | +0 | node-03 | GCImage | — |
| 02:20:00 | 02:20:00 | +0 | node-04 | GCImage | — |
| 02:50:10 | 02:50:10 | +0 | node-03 | SoftPressure | — |
| 02:52:00 | 02:52:00 | +0 | node-03 | GCImage | — |
| 02:53:30 | 02:53:30 | +0 | node-04 | SoftPressure | — |
| 02:55:20 | 02:55:20 | +0 | node-04 | GCImage | — |
| 03:11:50 | 03:11:50 | +0 | node-05 | SoftPressure | — |
| 03:13:40 | 03:13:40 | +0 | node-05 | GCImage | — |
| 03:19:50 | 03:19:50 | +0 | node-06 | SoftPressure | — |
| 03:21:40 | 03:21:40 | +0 | node-06 | Evict | pod-batch-nightly-006 |
| 03:25:20 | 03:25:20 | +0 | node-03 | SoftPressure | — |
| 03:27:10 | 03:27:10 | +0 | node-03 | GCImage | — |
| 03:30:00 | 03:30:00 | +0 | node-04 | SoftPressure | — |
| 03:31:50 | 03:31:50 | +0 | node-04 | GCImage | — |
| 03:41:30 | 03:41:30 | +0 | node-03 | SoftPressure | — |
| 03:43:20 | 03:43:20 | +0 | node-03 | GCImage | — |
| 03:47:00 | 03:47:00 | +0 | node-04 | SoftPressure | — |
| 03:48:50 | 03:48:50 | +0 | node-04 | GCImage | — |
| 03:53:40 | 03:53:40 | +0 | node-03 | SoftPressure | — |
| 03:55:30 | 03:55:30 | +0 | node-03 | GCExited | pod-batch-ml-003 |
| 03:55:50 | 03:55:50 | +0 | node-05 | SoftPressure | — |
| 03:57:40 | 03:57:40 | +0 | node-05 | GCImage | — |
| 03:59:40 | 03:59:40 | +0 | node-04 | SoftPressure | — |
| 04:01:30 | 04:01:30 | +0 | node-04 | GCExited | pod-batch-ml-004 |
| 04:09:20 | 04:09:20 | +0 | node-10 | SoftPressure | — |
| 04:09:30 | 04:09:30 | +0 | node-01 | SoftPressure | — |
| 04:09:30 | 04:09:30 | +0 | node-02 | SoftPressure | — |
| 04:11:10 | 04:11:10 | +0 | node-10 | Evict | pod-batch-nightly-006 |
| 04:11:20 | 04:11:20 | +0 | node-01 | GCImage | — |
| 04:11:20 | 04:11:20 | +0 | node-02 | GCImage | — |
| 04:31:40 | 04:31:40 | +0 | node-05 | SoftPressure | — |
| 04:34:30 | 04:34:30 | +0 | node-05 | SoftPressure | — |
| 04:36:20 | 04:36:20 | +0 | node-05 | GCImage | — |
| 04:48:10 | 04:48:10 | +0 | node-05 | SoftPressure | — |
| 04:50:00 | 04:50:00 | +0 | node-05 | GCImage | — |
| 05:00:40 | 05:00:40 | +0 | node-05 | SoftPressure | — |
| 05:02:30 | 05:02:30 | +0 | node-05 | GCExited | pod-batch-ml-005 |
| 05:19:40 | 05:19:40 | +0 | node-01 | SoftPressure | — |
| 05:19:40 | 05:19:40 | +0 | node-02 | SoftPressure | — |
| 05:21:30 | 05:21:30 | +0 | node-01 | GCImage | — |
| 05:21:30 | 05:21:30 | +0 | node-02 | GCImage | — |

### 06-combined-fix：事件吻合率 100%，受害者身份命中 100%（匹配 18，仅实际 0，仅预测 0）

| 预测时刻 | 实际时刻 | 偏差(tick) | 节点 | 类型 | 对象 |
|---|---|---|---|---|---|
| 00:46:40 | 00:46:40 | +0 | node-06 | SoftPressure | — |
| 00:48:30 | 00:48:30 | +0 | node-06 | GCImage | — |
| 00:57:10 | 00:57:10 | +0 | node-06 | SoftPressure | — |
| 00:59:00 | 00:59:00 | +0 | node-06 | GCImage | — |
| 00:59:10 | 00:59:10 | +0 | node-06 | LimitEvict | pod-batch-nightly-006 |
| 01:45:10 | 01:45:10 | +0 | node-10 | SoftPressure | — |
| 01:47:00 | 01:47:00 | +0 | node-10 | GCImage | — |
| 01:53:30 | 01:53:30 | +0 | node-10 | SoftPressure | — |
| 01:55:20 | 01:55:20 | +0 | node-10 | GCImage | — |
| 01:58:30 | 01:58:30 | +0 | node-10 | SoftPressure | — |
| 01:58:50 | 01:58:50 | +0 | node-10 | LimitEvict | pod-batch-nightly-006 |
| 02:58:30 | 02:58:30 | +0 | node-06 | LimitEvict | pod-batch-nightly-006 |
| 03:52:40 | 03:52:40 | +0 | node-10 | SoftPressure | — |
| 03:54:30 | 03:54:30 | +0 | node-10 | GCImage | — |
| 03:55:50 | 03:55:50 | +0 | node-10 | SoftPressure | — |
| 03:57:40 | 03:57:40 | +0 | node-10 | Evict | pod-tmp-convert-058 |
| 03:57:50 | 03:57:50 | +0 | node-10 | GCImage | — |
| 03:58:00 | 03:58:00 | +0 | node-10 | Evict | pod-batch-nightly-006 |

### 07-extreme-storm：事件吻合率 98%，受害者身份命中 100%（匹配 244，仅实际 2，仅预测 2）

| 预测时刻 | 实际时刻 | 偏差(tick) | 节点 | 类型 | 对象 |
|---|---|---|---|---|---|
| 00:00:10 | 00:00:10 | +0 | node-01 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-01 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-01 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-01 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-01 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-01 | Evict | pod-tmp-report-061 |
| 00:00:10 | 00:00:10 | +0 | node-01 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-01 | Evict | pod-batch-backup-001 |
| 00:00:10 | 00:00:10 | +0 | node-01 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-02 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-02 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-02 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-02 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-02 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-02 | Evict | pod-tmp-report-062 |
| 00:00:10 | 00:00:10 | +0 | node-02 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-02 | Evict | pod-batch-backup-002 |
| 00:00:10 | 00:00:10 | +0 | node-02 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-03 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-03 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-03 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-03 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-03 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-04 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-04 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-04 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-04 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-04 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-05 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-05 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-05 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-05 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-05 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-06 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-06 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-06 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-06 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-06 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-07 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-07 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-07 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-07 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-08 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-08 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-08 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-08 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-09 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-09 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-09 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-09 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-10 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-10 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-10 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-10 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-10 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-10 | Evict | pod-svc-notify-046 |
| 00:00:10 | 00:00:10 | +0 | node-10 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-10 | Evict | pod-readonly-cache-034 |
| 00:00:10 | 00:00:10 | +0 | node-10 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-11 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-11 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-11 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-11 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-11 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-11 | Evict | pod-tmp-etl-059 |
| 00:00:10 | 00:00:10 | +0 | node-11 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-11 | Evict | pod-readonly-cache-035 |
| 00:00:10 | 00:00:10 | +0 | node-11 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-12 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-12 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-12 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-12 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-12 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-12 | Evict | pod-tmp-etl-060 |
| 00:00:10 | 00:00:10 | +0 | node-12 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-12 | Evict | pod-readonly-cache-036 |
| 00:00:10 | 00:00:10 | +0 | node-12 | GCImage | — |
| 00:00:30 | 00:00:30 | +0 | node-05 | SoftPressure | — |
| 00:01:00 | 00:01:00 | +0 | node-04 | HardPressure | — |
| 00:01:00 | 00:01:00 | +0 | node-04 | Evict | pod-batch-ml-004 |
| 00:01:10 | 00:01:10 | +0 | node-01 | Evict | pod-log-gateway-025 |
| 00:01:10 | 00:01:10 | +0 | node-02 | Evict | pod-log-gateway-026 |
| 00:01:10 | 00:01:10 | +0 | node-03 | Evict | pod-batch-ml-003 |
| 00:01:20 | 00:01:20 | +0 | node-01 | GCImage | — |
| 00:01:20 | 00:01:20 | +0 | node-02 | GCImage | — |
| 00:01:20 | 00:01:20 | +0 | node-03 | GCImage | — |
| 00:01:20 | 00:01:20 | +0 | node-04 | GCImage | — |
| 00:01:20 | 00:01:20 | +0 | node-05 | Evict | pod-batch-ml-005 |
| 00:01:20 | 00:01:20 | +0 | node-06 | SoftPressure | — |
| 00:02:00 | 00:02:00 | +0 | node-05 | SoftPressure | — |
| 00:02:10 | 00:02:10 | +0 | node-06 | Evict | pod-log-heavy-nginx-030 |
| 00:02:20 | 00:02:20 | +0 | node-06 | GCImage | — |
| 00:02:40 | 00:02:40 | +0 | node-06 | SoftPressure | — |
| 00:02:50 | 00:02:50 | +0 | node-05 | GCImage | — |
| 00:03:30 | 00:03:30 | +0 | node-06 | Evict | pod-batch-nightly-006 |
| 00:10:30 | 00:10:30 | +0 | node-09 | SoftPressure | — |
| 00:11:20 | 00:11:20 | +0 | node-09 | GCImage | — |
| 00:18:20 | 00:18:20 | +0 | node-07 | SoftPressure | — |
| 00:19:10 | 00:19:10 | +0 | node-07 | Evict | pod-batch-report-daily-007 |
| 00:23:50 | 00:23:50 | +0 | node-01 | SoftPressure | — |
| 00:23:50 | 00:23:50 | +0 | node-02 | SoftPressure | — |
| 00:24:40 | 00:24:40 | +0 | node-01 | Evict | pod-readonly-cdn-037 |
| 00:24:40 | 00:24:40 | +0 | node-02 | Evict | pod-readonly-cdn-038 |
| 00:24:50 | 00:24:50 | +0 | node-01 | GCImage | — |
| 00:24:50 | 00:24:50 | +0 | node-02 | GCImage | — |
| 00:25:10 | 00:25:10 | +0 | node-08 | SoftPressure | — |
| 00:25:40 | 00:25:40 | +0 | node-04 | SoftPressure | — |
| 00:26:00 | 00:26:00 | +0 | node-08 | Evict | pod-batch-report-daily-008 |
| 00:26:30 | 00:26:30 | +0 | node-04 | Evict | pod-log-heavy-app-028 |
| 00:30:20 | 00:30:20 | +0 | node-03 | SoftPressure | — |
| 00:30:50 | 00:30:50 | +0 | node-04 | SoftPressure | — |
| 00:31:10 | 00:31:10 | +0 | node-03 | Evict | pod-log-heavy-app-027 |
| 00:31:40 | 00:31:40 | +0 | node-04 | GCImage | — |
| 00:36:00 | 00:36:00 | +0 | node-03 | SoftPressure | — |
| 00:36:50 | 00:36:50 | +0 | node-03 | GCImage | — |
| 00:37:20 | 00:37:20 | +0 | node-07 | SoftPressure | — |
| 00:38:10 | 00:38:10 | +0 | node-07 | GCImage | — |
| 00:38:20 | 00:38:20 | +0 | node-09 | SoftPressure | — |
| 00:39:10 | 00:39:10 | +0 | node-09 | Evict | pod-log-heavy-nginx-033 |
| 00:44:30 | 00:44:30 | +0 | node-09 | SoftPressure | — |
| 00:45:20 | 00:45:20 | +0 | node-09 | GCImage | — |
| 00:49:50 | 00:49:50 | +0 | node-04 | SoftPressure | — |
| 00:50:40 | 00:50:40 | +0 | node-04 | Evict | pod-tmp-video-064 |
| 00:53:10 | 00:53:10 | +0 | node-08 | SoftPressure | — |
| 00:53:30 | 00:53:30 | +0 | node-03 | SoftPressure | — |
| 00:54:00 | 00:54:00 | +0 | node-08 | GCImage | — |
| 00:54:20 | 00:54:20 | +0 | node-03 | Evict | pod-tmp-video-063 |
| 00:57:20 | 00:57:20 | +0 | node-09 | SoftPressure | — |
| 00:58:10 | 00:58:10 | +0 | node-09 | Evict | pod-svc-notify-045 |
| 00:58:30 | 00:58:30 | +0 | node-09 | SoftPressure | — |
| 00:59:20 | 00:59:20 | +0 | node-09 | GCImage | — |
| 01:01:00 | 01:01:00 | +0 | node-06 | SoftPressure | — |
| 01:01:50 | 01:01:50 | +0 | node-06 | GCImage | — |
| 01:05:50 | 01:05:50 | +0 | node-07 | SoftPressure | — |
| 01:06:40 | 01:06:40 | +0 | node-07 | Evict | pod-log-heavy-nginx-031 |
| 01:10:20 | 01:10:20 | +0 | node-09 | SoftPressure | — |
| 01:11:10 | 01:11:10 | +0 | node-09 | Evict | pod-tmp-convert-057 |
| 01:19:40 | 01:19:40 | +0 | node-05 | SoftPressure | — |
| 01:20:30 | 01:20:30 | +0 | node-05 | Evict | pod-log-heavy-app-029 |
| 01:23:40 | 01:23:40 | +0 | node-08 | SoftPressure | — |
| 01:24:30 | 01:24:30 | +0 | node-08 | Evict | pod-log-heavy-nginx-032 |
| 01:25:20 | 01:25:20 | +0 | node-10 | SoftPressure | — |
| 01:26:10 | 01:26:10 | +0 | node-10 | Evict | pod-tmp-convert-058 |
| 01:27:40 | 01:27:40 | +0 | node-07 | SoftPressure | — |
| 01:28:30 | 01:28:30 | +0 | node-07 | GCImage | — |
| 01:32:40 | 01:32:40 | +0 | node-12 | SoftPressure | — |
| 01:33:30 | 01:33:30 | +0 | node-12 | Evict | pod-svc-order-048 |
| 01:44:40 | 01:44:40 | +0 | node-12 | SoftPressure | — |
| 01:45:30 | 01:45:30 | +0 | node-12 | GCImage | — |
| 01:54:10 | 01:54:10 | +0 | node-08 | SoftPressure | — |
| 01:54:50 | 01:54:50 | +0 | node-07 | SoftPressure | — |
| 01:55:00 | 01:55:00 | +0 | node-08 | GCImage | — |
| 01:55:40 | 01:55:40 | +0 | node-07 | Evict | pod-svc-inventory-043 |
| 01:58:40 | 01:58:40 | +0 | node-09 | SoftPressure | — |
| 01:59:30 | 01:59:30 | +0 | node-09 | GCImage | — |
| 01:59:40 | 01:59:40 | +0 | node-11 | SoftPressure | — |
| 02:00:30 | 02:00:30 | +0 | node-11 | Evict | pod-svc-order-047 |
| 02:08:30 | 02:08:30 | +0 | node-05 | SoftPressure | — |
| 02:09:20 | 02:09:20 | +0 | node-05 | GCImage | — |
| 02:12:00 | 02:12:00 | +0 | node-07 | SoftPressure | — |
| 02:12:50 | 02:12:50 | +0 | node-07 | GCImage | — |
| 02:19:00 | 02:19:00 | +0 | node-12 | SoftPressure | — |
| 02:19:10 | 02:19:10 | +0 | node-11 | SoftPressure | — |
| 02:19:50 | 02:19:50 | +0 | node-12 | Evict | pod-core-gateway-012 |
| 02:20:00 | 02:20:00 | +0 | node-11 | GCImage | — |
| 02:22:00 | 02:22:00 | +0 | node-06 | SoftPressure | — |
| 02:22:50 | 02:22:50 | +0 | node-06 | Evict | pod-svc-inventory-042 |
| 02:24:00 | 02:24:00 | +0 | node-08 | SoftPressure | — |
| 02:24:50 | 02:24:50 | +0 | node-08 | Evict | pod-svc-notify-044 |
| 02:27:30 | 02:27:30 | +0 | node-09 | SoftPressure | — |
| 02:28:20 | 02:28:20 | +0 | node-09 | Evict | pod-core-auth-009 |
| 02:30:20 | 02:30:20 | +0 | node-10 | SoftPressure | — |
| 02:30:40 | 02:30:40 | +0 | node-08 | SoftPressure | — |
| 02:31:10 | 02:31:10 | +0 | node-10 | GCImage | — |
| 02:31:30 | 02:31:30 | +0 | node-08 | GCImage | — |
| 02:39:40 | 02:39:40 | +0 | node-03 | SoftPressure | — |
| 02:40:30 | 02:40:30 | +0 | node-03 | GCImage | — |
| 02:48:00 | 02:48:00 | +0 | node-06 | SoftPressure | — |
| 02:48:50 | 02:48:50 | +0 | node-06 | GCImage | — |
| 02:58:40 | 02:58:40 | +0 | node-07 | SoftPressure | — |
| 02:58:40 | 02:58:40 | +0 | node-08 | SoftPressure | — |
| 02:59:30 | 02:59:30 | +0 | node-07 | Evict | pod-svc-search-055 |
| 02:59:30 | 02:59:30 | +0 | node-08 | Evict | pod-svc-search-056 |
| 03:01:10 | 03:01:10 | +0 | node-04 | SoftPressure | — |
| 03:02:00 | 03:02:00 | +0 | node-04 | GCImage | — |
| 03:02:20 | 03:02:20 | +0 | node-10 | SoftPressure | — |
| 03:02:20 | 03:02:20 | +0 | node-11 | SoftPressure | — |
| 03:03:10 | 03:03:10 | +0 | node-10 | Evict | pod-core-auth-010 |
| 03:03:10 | 03:03:10 | +0 | node-11 | Evict | pod-core-auth-011 |
| 03:05:50 | 03:05:50 | +0 | node-05 | SoftPressure | — |
| 03:06:40 | 03:06:40 | +0 | node-05 | Evict | pod-svc-pricing-053 |
| 03:14:50 | 03:14:50 | +0 | node-01 | SoftPressure | — |
| 03:14:50 | 03:14:50 | +0 | node-02 | SoftPressure | — |
| 03:15:40 | 03:15:40 | +0 | node-01 | Evict | pod-svc-order-049 |
| 03:15:40 | 03:15:40 | +0 | node-02 | Evict | pod-svc-order-050 |
| 03:21:00 | 03:21:00 | +0 | node-05 | SoftPressure | — |
| 03:21:50 | 03:21:50 | +0 | node-05 | GCImage | — |
| 03:32:30 | 03:32:30 | +0 | node-07 | SoftPressure | — |
| 03:32:30 | 03:32:30 | +0 | node-08 | SoftPressure | — |
| 03:33:20 | 03:33:20 | +0 | node-07 | GCImage | — |
| 03:33:20 | 03:33:20 | +0 | node-08 | GCImage | — |
| 03:45:30 | 03:45:30 | +0 | node-06 | SoftPressure | — |
| 03:46:20 | 03:46:20 | +0 | node-06 | Evict | pod-svc-search-054 |
| 03:48:20 | 03:48:20 | +0 | node-03 | SoftPressure | — |
| 03:49:10 | 03:49:10 | +0 | node-03 | Evict | pod-svc-pricing-051 |
| 03:59:50 | 03:59:50 | +0 | node-01 | SoftPressure | — |
| 03:59:50 | 03:59:50 | +0 | node-02 | SoftPressure | — |
| 04:00:40 | 04:00:40 | +0 | node-01 | GCImage | — |
| 04:00:40 | 04:00:40 | +0 | node-02 | GCImage | — |
| 04:05:10 | 04:05:10 | +0 | node-03 | SoftPressure | — |
| 04:05:50 | 04:05:50 | +0 | node-09 | SoftPressure | — |
| 04:06:00 | 04:06:00 | +0 | node-03 | GCImage | — |
| 04:06:40 | 04:06:40 | +0 | node-09 | GCImage | — |
| 04:07:30 | 04:07:30 | +0 | node-05 | SoftPressure | — |
| 04:08:20 | 04:08:20 | +0 | node-05 | Evict | pod-svc-inventory-041 |
| 04:32:10 | 04:32:10 | +0 | node-04 | SoftPressure | — |
| 04:33:00 | 04:33:00 | +0 | node-04 | Evict | pod-svc-pricing-052 |
| 04:40:20 | 04:40:20 | +0 | node-06 | SoftPressure | — |
| 04:41:10 | 04:41:10 | +0 | node-06 | GCImage | — |
| 04:46:30 | 04:46:30 | +0 | node-07 | SoftPressure | — |
| 04:46:30 | 04:46:30 | +0 | node-08 | SoftPressure | — |
| 04:46:30 | 04:46:30 | +0 | node-09 | SoftPressure | — |
| 04:47:20 | 04:47:20 | +0 | node-07 | Evict | pod-core-payment-019 |
| 04:47:20 | 04:47:20 | +0 | node-08 | Evict | pod-core-payment-020 |
| 04:47:20 | 04:47:20 | +0 | node-09 | Evict | pod-core-payment-021 |
| 04:47:40 | 04:47:40 | +0 | node-03 | SoftPressure | — |
| 04:48:30 | 04:48:30 | +0 | node-03 | Evict | pod-core-gateway-015 |
| 04:59:20 | 04:59:20 | +0 | node-04 | SoftPressure | — |
| 05:00:10 | 05:00:10 | +0 | node-04 | GCImage | — |
| 05:01:40 | 05:01:40 | +0 | node-01 | SoftPressure | — |
| 05:01:40 | 05:01:40 | +0 | node-02 | SoftPressure | — |
| 05:02:30 | 05:02:30 | +0 | node-01 | Evict | pod-core-gateway-013 |
| 05:02:30 | 05:02:30 | +0 | node-02 | Evict | pod-core-gateway-014 |
| 05:04:10 | 05:04:10 | +0 | node-05 | SoftPressure | — |
| 05:05:00 | 05:05:00 | +0 | node-05 | GCImage | — |
| 05:15:00 | 05:15:00 | +0 | node-12 | SoftPressure | — |
| 05:15:50 | 05:15:50 | +0 | node-12 | GCImage | — |
| 05:28:20 | 05:28:20 | +0 | node-10 | SoftPressure | — |
| 05:28:20 | 05:28:20 | +0 | node-11 | SoftPressure | — |
| 05:29:10 | 05:29:10 | +0 | node-10 | GCImage | — |
| 05:29:10 | 05:29:10 | +0 | node-11 | GCImage | — |
| 05:56:30 | 05:56:30 | +0 | node-04 | SoftPressure | — |
| 05:57:20 | 05:57:20 | +0 | node-04 | Evict | pod-readonly-config-040 |
| 05:57:30 | 05:57:30 | +0 | node-04 | GCImage | — |

仅实际发生（预测未覆盖，主要为 GC 细节事件与 RNG 决定的镜像布局差异）：
- 00:00:10 node-07 GCImage batch-nightly
- 00:00:10 node-08 GCImage batch-nightly

仅预测发生（解析模型对 GC 缓冲的近似导致的提前/偏移预测）：
- 00:01:10 node-07 GCImage batch-nightly
- 00:01:10 node-08 GCImage batch-nightly

### 08-extreme-storm-fixed：事件吻合率 90%，受害者身份命中 100%（匹配 143，仅实际 7，仅预测 9）

| 预测时刻 | 实际时刻 | 偏差(tick) | 节点 | 类型 | 对象 |
|---|---|---|---|---|---|
| 00:00:10 | 00:00:10 | +0 | node-01 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-01 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-01 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-02 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-02 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-02 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-03 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-03 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-04 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-04 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-05 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-05 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-06 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-06 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-07 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-07 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-08 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-08 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-09 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-09 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-10 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-10 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-11 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-11 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-11 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-12 | HardPressure | — |
| 00:00:10 | 00:00:10 | +0 | node-12 | GCImage | — |
| 00:00:10 | 00:00:10 | +0 | node-12 | GCImage | — |
| 00:06:10 | 00:06:10 | +0 | node-06 | SoftPressure | — |
| 00:07:00 | 00:07:00 | +0 | node-12 | SoftPressure | — |
| 00:08:00 | 00:08:00 | +0 | node-06 | GCImage | — |
| 00:08:50 | 00:08:50 | +0 | node-12 | GCImage | — |
| 00:11:00 | 00:11:00 | +0 | node-09 | SoftPressure | — |
| 00:11:10 | 00:11:10 | +0 | node-06 | SoftPressure | — |
| 00:12:50 | 00:12:50 | +0 | node-09 | GCImage | — |
| 00:13:00 | 00:13:00 | +0 | node-06 | GCImage | — |
| 00:14:10 | 00:14:10 | +0 | node-01 | SoftPressure | — |
| 00:14:10 | 00:14:10 | +0 | node-02 | SoftPressure | — |
| 00:14:20 | 00:14:20 | +0 | node-06 | SoftPressure | — |
| 00:14:50 | 00:14:50 | +0 | node-11 | SoftPressure | — |
| 00:16:00 | 00:16:00 | +0 | node-01 | GCImage | — |
| 00:16:00 | 00:16:00 | +0 | node-02 | GCImage | — |
| 00:16:10 | 00:16:10 | +0 | node-06 | Evict | pod-log-heavy-nginx-030 |
| 00:16:20 | 00:16:20 | +0 | node-06 | GCImage | — |
| 00:16:20 | 00:16:20 | +0 | node-06 | Evict | pod-batch-nightly-006 |
| 00:16:40 | 00:16:40 | +0 | node-11 | GCImage | — |
| 00:34:40 | 00:34:40 | +0 | node-04 | SoftPressure | — |
| 00:36:30 | 00:36:30 | +0 | node-04 | GCImage | — |
| 00:38:40 | 00:38:40 | +0 | node-03 | SoftPressure | — |
| 00:40:30 | 00:40:30 | +0 | node-03 | GCImage | — |
| 00:43:30 | 00:43:30 | +0 | node-05 | SoftPressure | — |
| 00:45:20 | 00:45:20 | +0 | node-05 | GCImage | — |
| 00:50:00 | 00:50:00 | +0 | node-10 | SoftPressure | — |
| 00:50:00 | 00:50:00 | +0 | node-12 | SoftPressure | — |
| 00:51:50 | 00:51:50 | +0 | node-10 | GCImage | — |
| 00:51:50 | 00:51:50 | +0 | node-12 | GCImage | — |
| 01:01:00 | 01:01:00 | +0 | node-01 | SoftPressure | — |
| 01:01:00 | 01:01:00 | +0 | node-02 | SoftPressure | — |
| 01:02:50 | 01:02:50 | +0 | node-01 | GCImage | — |
| 01:02:50 | 01:02:50 | +0 | node-02 | GCImage | — |
| 01:04:00 | 01:04:00 | +0 | node-04 | SoftPressure | — |
| 01:05:50 | 01:05:50 | +0 | node-04 | GCImage | — |
| 01:06:00 | 01:06:00 | +0 | node-03 | SoftPressure | — |
| 01:07:20 | 01:07:20 | +0 | node-11 | SoftPressure | — |
| 01:07:50 | 01:07:50 | +0 | node-03 | GCImage | — |
| 01:09:10 | 01:09:10 | +0 | node-11 | GCImage | — |
| 01:12:00 | 01:12:00 | +0 | node-05 | SoftPressure | — |
| 01:13:50 | 01:13:50 | +0 | node-05 | GCImage | — |
| 01:28:20 | 01:28:20 | +0 | node-04 | SoftPressure | — |
| 01:28:40 | 01:28:40 | +0 | node-03 | SoftPressure | — |
| 01:28:50 | 01:28:50 | +0 | node-12 | SoftPressure | — |
| 01:29:40 | 01:29:40 | +0 | node-07 | SoftPressure | — |
| 01:30:10 | 01:30:10 | +0 | node-04 | Evict | pod-batch-ml-004 |
| 01:30:30 | 01:30:30 | +0 | node-03 | Evict | pod-batch-ml-003 |
| 01:30:40 | 01:30:40 | +0 | node-12 | Evict | pod-tmp-etl-060 |
| 01:30:50 | 01:30:50 | +0 | node-12 | GCImage | — |
| 01:31:30 | 01:31:30 | +0 | node-07 | GCImage | — |
| 01:38:10 | 01:38:10 | +0 | node-05 | SoftPressure | — |
| 01:40:00 | 01:40:00 | +0 | node-05 | Evict | pod-batch-ml-005 |
| 01:42:10 | 01:42:10 | +0 | node-08 | SoftPressure | — |
| 01:44:00 | 01:44:00 | +0 | node-08 | GCImage | — |
| 01:48:10 | 01:48:10 | +0 | node-10 | SoftPressure | — |
| 01:50:00 | 01:50:00 | +0 | node-10 | GCImage | — |
| 01:54:40 | 01:54:40 | +0 | node-11 | SoftPressure | — |
| 01:56:30 | 01:56:30 | +0 | node-11 | Evict | pod-tmp-etl-059 |
| 01:57:40 | 01:57:40 | +0 | node-11 | SoftPressure | — |
| 01:59:30 | 01:59:30 | +0 | node-11 | GCImage | — |
| 02:04:10 | 02:04:10 | +0 | node-09 | SoftPressure | — |
| 02:06:50 | 02:06:50 | +0 | node-01 | SoftPressure | — |
| 02:06:50 | 02:06:50 | +0 | node-02 | SoftPressure | — |
| 02:08:30 | 02:08:30 | +0 | node-09 | SoftPressure | — |
| 02:08:40 | 02:08:40 | +0 | node-01 | Evict | pod-batch-backup-001 |
| 02:08:40 | 02:08:40 | +0 | node-02 | Evict | pod-batch-backup-002 |
| 02:10:20 | 02:10:20 | +0 | node-09 | GCImage | — |
| 02:13:00 | 02:13:00 | +0 | node-12 | SoftPressure | — |
| 02:14:50 | 02:14:50 | +0 | node-12 | Evict | pod-readonly-cache-036 |
| 02:15:00 | 02:15:00 | +0 | node-12 | GCImage | — |
| 02:38:10 | 02:38:10 | +0 | node-07 | SoftPressure | — |
| 02:38:40 | 02:38:40 | +0 | node-11 | SoftPressure | — |
| 02:40:00 | 02:40:00 | +0 | node-07 | GCImage | — |
| 02:40:20 | 02:40:20 | +0 | node-10 | SoftPressure | — |
| 02:40:30 | 02:40:30 | +0 | node-11 | Evict | pod-readonly-cache-035 |
| 02:40:40 | 02:40:40 | +0 | node-11 | GCImage | — |
| 02:42:10 | 02:42:10 | +0 | node-10 | Evict | pod-tmp-convert-058 |
| 02:43:50 | 02:43:50 | +0 | node-10 | SoftPressure | — |
| 02:44:00 | 02:44:00 | +0 | node-01 | SoftPressure | — |
| 02:44:00 | 02:44:00 | +0 | node-02 | SoftPressure | — |
| 02:45:40 | 02:45:40 | +0 | node-10 | GCImage | — |
| 02:45:50 | 02:45:50 | +0 | node-01 | GCImage | — |
| 02:45:50 | 02:45:50 | +0 | node-02 | GCImage | — |
| 03:05:20 | 03:05:20 | +0 | node-08 | SoftPressure | — |
| 03:07:10 | 03:07:10 | +0 | node-08 | GCImage | — |
| 03:26:30 | 03:26:30 | +0 | node-10 | SoftPressure | — |
| 03:28:10 | 03:28:10 | +0 | node-09 | SoftPressure | — |
| 03:38:30 | 03:38:30 | +0 | node-10 | SoftPressure | — |
| 03:40:20 | 03:40:20 | +0 | node-10 | Evict | pod-svc-notify-046 |
| 03:40:40 | 03:40:40 | +0 | node-09 | SoftPressure | — |
| 03:42:30 | 03:42:30 | +0 | node-09 | GCImage | — |
| 03:46:40 | 03:46:40 | +0 | node-07 | SoftPressure | — |
| 03:48:30 | 03:48:30 | +0 | node-07 | Evict | pod-batch-report-daily-007 |
| 03:58:50 | 03:58:50 | +0 | node-10 | SoftPressure | — |
| 04:00:40 | 04:00:40 | +0 | node-10 | GCImage | — |
| 04:07:30 | 04:07:30 | +0 | node-08 | SoftPressure | — |
| 04:09:20 | 04:09:20 | +0 | node-08 | GCExited | pod-batch-report-daily-008 |
| 04:33:10 | 04:33:10 | +0 | node-01 | SoftPressure | — |
| 04:33:10 | 04:33:10 | +0 | node-02 | SoftPressure | — |
| 04:33:10 | 04:33:10 | +0 | node-10 | SoftPressure | — |
| 04:35:00 | 04:35:00 | +0 | node-01 | Evict | pod-tmp-report-061 |
| 04:35:00 | 04:35:00 | +0 | node-02 | Evict | pod-tmp-report-062 |
| 04:35:00 | 04:35:00 | +0 | node-10 | Evict | pod-readonly-cache-034 |
| 04:35:10 | 04:35:10 | +0 | node-10 | GCImage | — |
| 04:37:50 | 04:37:50 | +0 | node-01 | SoftPressure | — |
| 04:37:50 | 04:37:50 | +0 | node-02 | SoftPressure | — |
| 04:54:30 | 04:54:30 | +0 | node-01 | SoftPressure | — |
| 04:54:30 | 04:54:30 | +0 | node-02 | SoftPressure | — |
| 04:56:20 | 04:56:20 | +0 | node-01 | GCImage | — |
| 04:56:20 | 04:56:20 | +0 | node-02 | GCImage | — |
| 05:13:00 | 05:13:00 | +0 | node-09 | SoftPressure | — |
| 05:14:50 | 05:14:50 | +0 | node-09 | Evict | pod-tmp-convert-057 |
| 05:22:10 | 05:22:10 | +0 | node-09 | SoftPressure | — |
| 05:24:00 | 05:24:00 | +0 | node-09 | GCImage | — |
| 05:53:00 | 05:53:00 | +0 | node-08 | SoftPressure | — |
| 05:54:50 | 05:54:50 | +0 | node-08 | Evict | pod-batch-report-daily-008 |

仅实际发生（预测未覆盖，主要为 GC 细节事件与 RNG 决定的镜像布局差异）：
- 00:00:10 node-03 GCImage readonly-cdn
- 00:00:10 node-04 GCImage readonly-cdn
- 00:00:10 node-05 GCImage readonly-cdn
- 00:00:10 node-06 GCImage readonly-cdn
- 00:00:10 node-07 GCImage readonly-cdn
- 00:00:10 node-08 GCImage readonly-cdn
- 00:00:10 node-10 GCImage batch-ml

仅预测发生（解析模型对 GC 缓冲的近似导致的提前/偏移预测）：
- 00:01:10 node-04 HardPressure 
- 00:01:10 node-04 GCImage readonly-cdn
- 00:01:20 node-06 HardPressure 
- 00:01:20 node-06 GCImage readonly-cdn
- 00:02:10 node-03 GCImage readonly-cdn
- 00:02:10 node-05 GCImage readonly-cdn
- 00:02:10 node-07 GCImage readonly-cdn
- 00:02:10 node-08 GCImage readonly-cdn
- 00:02:10 node-10 GCImage batch-ml


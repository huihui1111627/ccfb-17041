# 节点磁盘压力与容器驱逐模拟器（disk-pressure-sim）

用 Go 离散时间模拟一次真实生产事故：一个批处理容器往可写层狂写临时文件，撑爆节点磁盘，
平台按 QoS / 优先级 / 超用量规则驱逐，先被赶走的却是低优先级、没设存储限额的邻居容器；
被驱逐容器重调度到别的节点后继续写盘，把压力传播到整个集群。

## 它能回答的四个问题

1. **推演压力何时触发、先清理什么、按什么顺序驱逐谁** —— 每个事件带完整理由（QoS 档位、
   PriorityClass、实际用量、请求量、超用倍数），软阈值有宽限期、硬阈值立即驱逐，
   驱逐前先回收未使用镜像、再回收已退出容器层。
2. **为什么写盘最多的容器没被先赶走，以及该给哪些容器设多大的存储请求/上限** ——
   模拟器基于基线实测峰值 + 稳态解析值给每个画像输出 request/limit 建议。
3. **驱逐后会不会把问题传到其他节点、传多快、集群多久稳定** —— 重调度带传播链
   （来源节点 → 重建节点）、每节点首次驱逐时刻、集群稳定时刻。
4. **四种改法的效果** —— per-pod 存储上限、日志轮转收紧、临时目录改 tmpfs、
   阈值/宽限期调优，以及组合修复，真跑验证核心交易服务零驱逐。

## 运行

```bash
go run .            # 跑全部 8 个场景，结果写到 outputs/，生成 report.md
go test ./...       # 单元测试（QoS、轮转、tmpfs、排序、极端风暴、确定性、预测一致性）
go run . web        # 启动 http://localhost:8080 可视化页面
```

## 场景

| 场景 | 说明 |
|---|---|
| 01-baseline | 基线：单个 runaway 批处理撑爆节点，邻居被连坐 |
| 02-storage-limits | 改法一：每个画像设 request/limit，runaway 撞自身限额（LimitEvict） |
| 03-log-rotation | 改法二：日志单文件/保留份数减半 |
| 04-tmpfs-temp | 改法三：所有临时目录改 tmpfs，不计节点磁盘 |
| 05-threshold-tuning | 改法四：软/硬阈值降低、宽限期缩短 |
| 06-combined-fix | 四法叠加，核心服务零驱逐 |
| 07-extreme-storm | 极端风暴（小盘 + 无法回填），复现核心交易服务被驱逐 |
| 08-extreme-storm-fixed | 同极端条件 + 组合修复，验证核心服务仍零驱逐 |

## 模拟了哪些磁盘来源

- **可写层（writable layer）**：无界增长，runaway 的主要失控点；批处理周期重启会留下已退出容器层。
- **日志（logs）**：活动文件增长，到 `LogMaxFile` 轮转，最多保留 `LogMaxFiles` 代，超量删除。
- **临时目录卷（temp）**：有 `TempMax` 自清理上限；标记 tmpfs 后计入内存、不计节点磁盘。
- **镜像存储（images）**：节点级共享，初始含未使用镜像，压力时按大小从大到小回收。

## 两套独立实现 + 逐事件比对

- `internal/sim/engine.go`：真实离散时间模拟器（事实来源）。
- `internal/sim/predictor.go`：**不调用引擎**的独立解析预测器，自己重建布局、闭式推演
  增长与阈值时刻、独立实现同一套排序规则。
- `internal/sim/compare.go`：把两者的压力标记 / GC / 驱逐事件按 ±3 tick 窗口逐事件比对，
  并单独计算"受害者身份命中率"（忽略时刻，只比 节点+Pod 多重集合）。

## 代码结构

```
internal/model/types.go   数据模型（画像、场景、事件、快照、统计）
internal/sim/profiles.go  24 种容器画像 + 部署清单
internal/sim/engine.go    离散时间模拟引擎（增长、轮转、GC、阈值、排序驱逐、重调度）
internal/sim/predictor.go 独立解析预测器
internal/sim/compare.go   预测 vs 实际逐事件比对
internal/sim/recommend.go request/limit 建议
internal/sim/scenarios.go 8 个场景定义
web/static/index.html     单文件可视化（堆叠曲线、阈值线、事件菱形、重调度流向）
outputs/                  每个场景的 JSON、比对结果、report.md
```

## 关键建模取舍（诚实说明）

- 时间粒度 10s/tick；所有速率单位 MiB/tick。
- 重调度的**精确目标节点**依赖连续空闲空间排序，解析预测器只做近似，因此 Reschedule
  事件不计入吻合率；但"先赶走谁"（受害者身份）在 7/8 场景 100% 命中。
- 存储限额场景的 LimitEvict 时刻在重调度生命周期漂移后会有偏差（事件吻合 31%），
  但肇事主体 batch-nightly 的 4 次限额驱逐时刻预测完全精确。
- 正常基线在 QoS 保护下核心服务不会被驱逐（符合真实 K8s）；核心被驱逐只在专门的
  极端风暴场景（全集群耗尽 + 无法回填）出现，用于复现事故最恶劣时刻。

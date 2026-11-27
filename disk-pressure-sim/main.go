package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"

	"disksim/internal/model"
	"disksim/internal/sim"
	"disksim/web"
)

const outDir = "outputs"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "web" {
		serveWeb()
		return
	}
	runSimulations()
}

func runSimulations() {
	results, comparisons := sim.RunAll()
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		fatal(err)
	}
	base0 := results[0].Scenario
	fmt.Printf("== 节点磁盘压力 / 容器驱逐模拟器 ==\n")
	fmt.Printf("集群: %d 节点 x %.0f GiB, %d 个 Pod, 24 种容器画像, 模拟 6 小时 (10s/tick, %d tick)\n\n",
		base0.NodeCount, base0.NodeCapMiB/1024, len(results[0].FinalPods), base0.Ticks)

	index := make([]map[string]any, 0, len(results))
	for i, res := range results {
		path := filepath.Join(outDir, res.Scenario.Name+".json")
		writeJSON(path, res)
		writeJSON(filepath.Join(outDir, res.Scenario.Name+".comparison.json"), comparisons[i])
		st := res.Stats
		fmt.Printf("[%s] %s\n", res.Scenario.Name, res.Scenario.Description)
		fmt.Printf("    驱逐总数=%d (限额驱逐=%d, 核心服务驱逐=%d), 重调度=%d\n",
			st.TotalEvictions, st.LimitEvictions, st.CoreEvictions, st.Reschedules)
		fmt.Printf("    触压节点: 软=%d 硬=%d, GC回收=%.0f MiB, 集群峰值=%.1f%%, 稳定时刻=%s\n",
			st.NodesHitSoft, st.NodesHitHard, st.GCReclaimedMiB,
			st.MaxClusterUsedPct, tickTime(st.StableTick))
		fmt.Printf("    预测事件吻合率=%.0f%%，受害者身份命中率=%.0f%% (匹配=%d, 仅实际=%d, 仅预测=%d)\n\n",
			comparisons[i].MatchRate*100, comparisons[i].VictimIdentityRate*100,
			len(comparisons[i].Matched), len(comparisons[i].OnlyActual), len(comparisons[i].OnlyPredicted))
		index = append(index, map[string]any{
			"name":        res.Scenario.Name,
			"description": res.Scenario.Description,
			"stats":       st,
			"matchRate":   comparisons[i].MatchRate,
		})
	}
	writeJSON(filepath.Join(outDir, "index.json"), index)

	// Human-readable analytical report answering the four questions.
	report := buildReport(results, comparisons)
	if err := os.WriteFile(filepath.Join(outDir, "report.md"), []byte(report), 0o644); err != nil {
		fatal(err)
	}
	fmt.Printf("结果已写入 %s/，分析报告: %s/report.md\n", outDir, outDir)
	fmt.Println("查看页面: go run . web  →  http://localhost:8080")
}

func serveWeb() {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		fatal(err)
	}
	// Refresh data on server start so the page always reflects current code.
	results, comparisons := sim.RunAll()
	for i, res := range results {
		writeJSON(filepath.Join(outDir, res.Scenario.Name+".json"), res)
		writeJSON(filepath.Join(outDir, res.Scenario.Name+".comparison.json"), comparisons[i])
	}
	writeJSON(filepath.Join(outDir, "index.json"),
		makeIndex(results, comparisons))
	mux := web.Handler(outDir)
	addr := ":8080"
	fmt.Printf("Web 页面: http://localhost%s\n", addr)
	if err := http.ListenAndServe(addr, mux); err != nil {
		fatal(err)
	}
}

func makeIndex(results []model.ScenarioResult, comparisons []model.PredictionComparison) []map[string]any {
	index := make([]map[string]any, 0, len(results))
	for i, res := range results {
		index = append(index, map[string]any{
			"name":        res.Scenario.Name,
			"description": res.Scenario.Description,
			"stats":       res.Stats,
			"matchRate":   comparisons[i].MatchRate,
		})
	}
	return index
}

func writeJSON(path string, v any) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		fatal(err)
	}
}

func tickTime(tick int) string {
	if tick < 0 {
		return "未触发"
	}
	sec := tick * 10
	return fmt.Sprintf("%02d:%02d:%02d", sec/3600, (sec%3600)/60, sec%60)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

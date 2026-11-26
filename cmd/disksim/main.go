package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	"disksim/internal/sim"
	"disksim/internal/web"
)

func main() {
	serve := flag.Bool("serve", true, "跑完后启动 Web 页面")
	addr := flag.String("addr", ":8080", "Web 监听地址")
	out := flag.String("out", "simdata.json", "结果 JSON 输出路径（空字符串则不写文件）")
	flag.Parse()

	start := time.Now()
	fmt.Println("开始模拟：14 节点 / 24 画像 / 6 场景 / 每场景 900 tick（2.5 小时）...")
	bundle := sim.RunAll()
	fmt.Printf("模拟完成，耗时 %v\n\n", time.Since(start))
	bundle.PrintSummary()

	if *out != "" {
		data, err := json.MarshalIndent(bundle, "", "  ")
		if err != nil {
			fail(err)
		}
		if err := os.WriteFile(*out, data, 0o644); err != nil {
			fail(err)
		}
		fmt.Printf("\n完整结果已写入 %s（%.1f MB）\n", *out, float64(len(data))/1024/1024)
	}

	if !*serve {
		return
	}
	h, err := web.Handler(bundle)
	if err != nil {
		fail(err)
	}
	fmt.Printf("\n页面地址：http://localhost%s （Ctrl-C 退出）\n", *addr)
	srv := &http.Server{Addr: *addr, Handler: h, ReadHeaderTimeout: 10 * time.Second}
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "错误:", err)
	os.Exit(1)
}

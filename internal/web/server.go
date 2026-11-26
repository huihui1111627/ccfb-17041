package web

import (
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"

	"disksim/internal/sim"
)

//go:embed static/*
var staticFS embed.FS

// Handler 返回页面与数据接口的 http.Handler。
func Handler(bundle *sim.RunBundle) (http.Handler, error) {
	mux := http.NewServeMux()
	data, err := json.Marshal(bundle)
	if err != nil {
		return nil, err
	}
	mux.HandleFunc("GET /api/data", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write(data)
	})
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		return nil, err
	}
	mux.Handle("GET /", http.FileServerFS(sub))
	return mux, nil
}

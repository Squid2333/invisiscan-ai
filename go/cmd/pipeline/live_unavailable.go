//go:build !libavcodec || !cgo

package main

import (
	"context"
	"fmt"
	"log/slog"
)

// 这个文件是“没装 FFmpeg 时的占位实现”。
//
// 真正的 live.go 带 build tag（libavcodec && cgo），不加标签就不参与编译；
// 但 main.go 里无条件调用了 runLive，所以必须有个同名函数补位，否则整包编不过。
//
// 它不静默返回 nil，而是明确报错：免得别人在没编译标的机器上跑 -live，
// 看到“正常退出”还以为拉流成功了。
func runLive(_ context.Context, _ string, _ *slog.Logger) error {
	return fmt.Errorf("真实拉流需要 FFmpeg 开发库，并使用 CGO_ENABLED=1 和 -tags libavcodec 构建")
}

//go:build libavcodec && cgo

package main

import (
	"context"
	"fmt"
	"log/slog"

	invisiscanv1 "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/config"
	"github.com/Squid2333/invisiscan-ai/go/internal/pipeline"
)

// runLive 是 -live 模式的入口，三件事就完了：读“真实拉流”配置、建 gRPC 连接、交给 pipeline.RunLive。
//
// 和 mock 模式最大的区别：这里不连数据库。真实流这一阶段只测“拉流 → 限帧 → 送推理 → 收结果”
// 的调度和耗时，还不写库，所以数据库那条路整段省掉。
func runLive(ctx context.Context, configPath string, logger *slog.Logger) error {
	cfg, err := config.LoadLive(configPath)
	if err != nil {
		return fmt.Errorf("加载真实拉流配置: %w", err)
	}
	if cfg.DepthTarget != "" {
		return pipeline.RunRealtime(ctx, cfg, logger)
	}
	conn, err := pipeline.NewPerceptionConnection(cfg.PerceptionTarget, cfg.MaxMessageBytes)
	if err != nil {
		return fmt.Errorf("创建感知连接: %w", err)
	}
	defer conn.Close()
	return pipeline.RunLive(ctx, cfg, invisiscanv1.NewPerceptionServiceClient(conn), logger)
}

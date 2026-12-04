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

// runLive 读取真实拉流配置。双服务模式可按配置接入事件与轨迹写库。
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

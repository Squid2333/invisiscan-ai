// pipeline 命令有两种运行模式：
//   - 默认：mock 回放（阶段一留下的确定性 70 帧），连数据库、写事件和轨迹，用来验收数据层与状态机；
//   - -live：真实 RTSP 拉流，只测“拉流 → 限帧 → 推理”这条链路，不碰数据库。
//
// 两种模式共用一份 YAML，但校验入口不同（config.Load 和 config.LoadLive），
// 所以同一个配置文件在两种模式下能通过的检查并不一样。
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/config"
	"github.com/Squid2333/invisiscan-ai/go/internal/pipeline"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	configPath := flag.String("config", "config/dev.yaml", "path to pipeline YAML config")
	live := flag.Bool("live", false, "读取真实 RTSP 并发送到感知服务")
	duration := flag.Duration("duration", 0, "真实拉流的测量时长，0 表示持续运行")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *configPath, *live, *duration, logger); err != nil {
		logger.Error("pipeline stopped", "error", err)
		os.Exit(1)
	}
}

// run 按开关分流：-live 交给 runLive，其余走原来的 mock 回放。
//
// duration 只对 -live 有意义（测一段时间就停），所以在最前面就拦住误用：
// 不带 -live 却给了 -duration，直接报错——免得命令看起来生效了，其实被忽略。
func run(ctx context.Context, configPath string, live bool, duration time.Duration, logger *slog.Logger) error {
	if duration < 0 || (!live && duration != 0) {
		return fmt.Errorf("duration 必须为非负数，仅用于真实拉流")
	}
	if live {
		if duration > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, duration)
			defer cancel()
		}
		return runLive(ctx, configPath, logger)
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("load pipeline config: %w", err)
	}

	startupCtx, cancelStartup := context.WithTimeout(ctx, cfg.StartupTimeout)
	defer cancelStartup()

	dbConfig, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("parse database URL: %w", err)
	}
	db, err := pgxpool.NewWithConfig(startupCtx, dbConfig)
	if err != nil {
		return fmt.Errorf("create database pool: %w", err)
	}
	defer db.Close()
	if err := db.Ping(startupCtx); err != nil {
		return fmt.Errorf("ping database: %w", err)
	}

	conn, err := pipeline.NewPerceptionConnection(cfg.PerceptionTarget, cfg.MaxMessageBytes)
	if err != nil {
		return fmt.Errorf("create perception connection: %w", err)
	}
	defer conn.Close()

	client := invisiscanv1.NewPerceptionServiceClient(conn)
	return pipeline.RunMock(ctx, startupCtx, cfg, db, client, logger)
}

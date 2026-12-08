//go:build libavcodec && cgo

package pipeline

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	invisiscanv1 "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/config"
	"github.com/Squid2333/invisiscan-ai/go/internal/ingest"
)

type liveRunner func(context.Context, frameSource) (scheduleStats, error)

// RunLive 把真实 RTSP 流接到感知服务：拉流 → 限帧 → 发帧 → 收结果，最后打一份测量报告。
//
// source 这个闭包是“把 ingest.Run 掰成调度器要的形状”：调度器只认
// func(ctx, offer)，并不关心帧是从真流来的还是假数据来的——测试里换成假源就能跑。
//
// 报告里的字段分三类：
//   - 数量：decoded 解出多少帧、overwritten 因为推理忙被覆盖掉多少、selected 真正发了多少；
//   - 时间：slot_wait 从进槽到发出等了多久（能看出限帧节拍准不准）、rpc 一次推理往返多久；
//   - 吞吐：payload_mib_per_second 每秒送进去多少数据、dispatch_fps 实际发帧速率。
//
// 结尾那个判断有点绕：如果测量窗口到了（DeadlineExceeded）却一帧结果都没收到，
// 说明链路根本没通，得报错；否则调用方只会看到“测完了、就是没数据”，容易误判成正常。
func RunLive(ctx context.Context, cfg config.Config, client invisiscanv1.PerceptionServiceClient, logger *slog.Logger) error {
	return runLive(ctx, cfg, logger, func(ctx context.Context, source frameSource) (scheduleStats, error) {
		return runScheduled(ctx, cfg, source, client, logger)
	})
}

// RunRealtime 启动两条实时感知流。配置本地数据库时，调度器把结果交给跟踪和事件状态机。
func RunRealtime(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
	depth, err := NewPerceptionConnection(cfg.DepthTarget, cfg.MaxMessageBytes)
	if err != nil {
		return fmt.Errorf("创建深度连接: %w", err)
	}
	defer depth.Close()
	detection, err := NewPerceptionConnection(cfg.DetectionTarget, cfg.MaxMessageBytes)
	if err != nil {
		return fmt.Errorf("创建检测连接: %w", err)
	}
	defer detection.Close()
	open, err := realtimeOpener(cfg, invisiscanv1.NewDepthServiceClient(depth),
		invisiscanv1.NewPersonDetectionServiceClient(detection), logger)
	if err != nil {
		return err
	}
	postTrack, closePostTrack, err := configuredPostTrack(ctx, cfg)
	if err != nil {
		return err
	}
	defer closePostTrack()
	return runLive(ctx, cfg, logger, func(ctx context.Context, source frameSource) (scheduleStats, error) {
		if cfg.DatabaseURL != "" {
			return runRealtimeTracked(ctx, cfg, source, open, logger, postTrack)
		}
		return runScheduledWith(ctx, cfg, source, open, logger, nil)
	})
}

// runLive 适配真实采集源，并在运行结束时记录调度统计。
func runLive(ctx context.Context, cfg config.Config, logger *slog.Logger, run liveRunner) error {
	source := func(ctx context.Context, offer func(ingest.Frame)) error {
		return ingest.Run(ctx, cfg.RTSPURL, ingest.Options{
			SenderReportTimeout: 30 * time.Second, ReconnectDelay: time.Second,
		}, logger, offer)
	}
	stats, err := run(ctx, source)
	fields := []any{
		"perception_max_fps", cfg.PerceptionMaxFPS, "decoded", stats.decoded, "overwritten", stats.overwritten,
		"selected", stats.selected, "responses", stats.responses, "pending", stats.pending,
		"first_frame_seq", stats.firstSeq, "last_frame_seq", stats.lastSeq,
		"payload_bytes", stats.payloadBytes, "elapsed_seconds", stats.elapsed.Seconds(),
	}
	if stats.responses != 0 {
		samples := time.Duration(stats.responses)
		active := stats.lastReplyAt.Sub(stats.firstSentAt).Seconds()
		fields = append(fields, "slot_wait_mean_ms", durationMS(stats.slotWait.total/samples),
			"slot_wait_max_ms", durationMS(stats.slotWait.max), "rpc_mean_ms", durationMS(stats.rpc.total/samples),
			"rpc_max_ms", durationMS(stats.rpc.max), "active_seconds", active,
			"payload_mib_per_second", (float64(stats.payloadBytes)/(1<<20))/active)
	}
	if stats.responses > 1 {
		fields = append(fields, "dispatch_fps", float64(stats.responses-1)/stats.lastSentAt.Sub(stats.firstSentAt).Seconds())
	}
	if cfg.DepthTarget != "" {
		fields = append(fields, "warmups", stats.warmups, "rpc_reconnects", stats.rpcReconnects,
			"handoff_bytes", stats.handoffBytes, "detections", stats.detections)
		if stats.responses > 0 {
			samples := time.Duration(stats.responses)
			fields = append(fields,
				"depth_rpc_mean_ms", durationMS(stats.depthRPC.total/samples),
				"detection_rpc_mean_ms", durationMS(stats.detectionRPC.total/samples),
				"depth_compute_mean_ms", stats.depthComputeMS/float64(stats.responses),
				"detection_compute_mean_ms", stats.detectionComputeMS/float64(stats.responses),
				"handoff_mib_per_second", (float64(stats.handoffBytes)/(1<<20))/stats.lastReplyAt.Sub(stats.firstSentAt).Seconds())
		}
	}
	fields = appendTiming(fields, "decode", stats.decode)
	fields = appendTiming(fields, "handoff_overhead", stats.handoffOverhead)
	fields = appendTiming(fields, "tracking", stats.tracking)
	fields = appendTiming(fields, "crop", stats.crop)
	fields = appendTiming(fields, "database_write", stats.databaseWrite)
	logger.Info("真实流感知测量结束", fields...)
	if err == nil && stats.responses == 0 && ctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("测量期间没有收到有效的感知响应")
	}
	return err
}

// appendTiming 只输出有样本的环节，并注明各自的平均值分母。
func appendTiming(fields []any, name string, timing durationStats) []any {
	if timing.samples == 0 {
		return fields
	}
	return append(fields, name+"_samples", timing.samples,
		name+"_mean_ms", durationMS(timing.total)/float64(timing.samples),
		name+"_max_ms", durationMS(timing.max))
}

// durationMS 把 Go 的 Duration 换成毫秒浮点数，纯粹是为了日志里好看、好比较。
func durationMS(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
}

package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	pb "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/config"
	"github.com/Squid2333/invisiscan-ai/go/internal/ingest"
	"github.com/Squid2333/invisiscan-ai/go/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// runRealtimeTracked 在真实调度循环里启用写库。锁和所有写入使用同一连接。
func runRealtimeTracked(ctx context.Context, cfg config.Config, source frameSource, open scheduledOpener,
	logger *slog.Logger, options postTrackOptions) (scheduleStats, error) {
	startup, stopStartup := context.WithTimeout(ctx, cfg.StartupTimeout)
	defer stopStartup()
	pool, err := pgxpool.New(startup, cfg.DatabaseURL)
	if err != nil {
		return scheduleStats{}, fmt.Errorf("打开实时数据库: %w", err)
	}
	defer pool.Close()
	session, err := store.AcquireCamera(startup, pool, cfg.CameraID)
	if err != nil {
		return scheduleStats{}, err
	}
	defer session.Close()
	if _, _, err := session.EnabledCameraDimensions(startup, cfg.CameraID); err != nil {
		return scheduleStats{}, fmt.Errorf("查找已启用的相机 %d: %w", cfg.CameraID, err)
	}
	recovery, err := session.Reconcile(startup, options.reidEnabled)
	if err != nil {
		return scheduleStats{}, err
	}
	stopStartup()
	logger.Info("实时相机已接管", "camera_id", cfg.CameraID, "ended_tracks", recovery.EndedTracks,
		"closed_events", recovery.ClosedEvents)

	bodies := newBodyWriter(cfg.BlobRoot)
	defer bodies.close()
	state := realtimeFSM{fsm: newEventFSM(session.Store, cfg, logger, &botSortTracker{}, cfg.CameraID, "")}
	state.fsm.bodies = bodies
	// Reconcile 已提交。worker 用连接池的独立连接立即扫描，该相机的实时连接继续负责写点。
	worker := newPostTrackWorker(store.New(pool), cfg.CameraID, cfg.InstanceID, options)
	state.fsm.trackEnded = worker.notify
	ctx, stopWorker := context.WithCancel(ctx)
	defer stopWorker()
	workerDone := make(chan error, 1)
	go func() {
		err := worker.run(ctx)
		workerDone <- err
		if err != nil {
			stopWorker()
		}
	}()

	stats, err := runScheduledWith(ctx, cfg, source, open, logger, state.consume)
	if err == nil {
		// 普通退出时把缓冲的点和图写完。运行失败时，留给下次启动的恢复流程。
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		err = state.fsm.closeEvent(shutdown, "shutdown", "shutdown")
	}
	stats.tracking, stats.crop, stats.databaseWrite = state.fsm.tracking, state.fsm.crop, state.fsm.databaseWrite
	stopWorker()
	return stats, errors.Join(err, <-workerDone)
}

// realtimeFSM 区分普通事件边界与推理时序中断。前者保留跟踪器，后者重建。
type realtimeFSM struct {
	fsm   *eventFSM
	epoch uint64
}

// consume 接收经过调度和帧号校验的单帧结果。预热帧不会进入这个方法。
func (r *realtimeFSM) consume(ctx context.Context, frame *pb.FrameRequest, result *pb.FrameResult,
	clockSource ingest.ClockSource, epoch uint64) error {
	if result == nil || result.InferWidth <= 0 || result.InferHeight <= 0 || len(result.GmcWarp) != 6 {
		return fmt.Errorf("感知回包缺少有效推理尺寸或 GMC 矩阵")
	}
	for _, detection := range result.Detections {
		if detection.GetBox() == nil {
			return fmt.Errorf("感知回包中有人体检测缺少框")
		}
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if r.epoch != 0 && r.epoch != epoch {
		// 旧事件和轨迹止于最后一次输出。重建后 GMC 没有上一条流的图像，ID 也从头分配。
		if err := r.fsm.closeEvent(writeCtx, "shutdown", "shutdown"); err != nil {
			return err
		}
		r.fsm.tracker = &botSortTracker{}
		clear(r.fsm.tracks)
	}
	r.epoch = epoch
	return r.fsm.step(writeCtx, frame, result, clockSource)
}

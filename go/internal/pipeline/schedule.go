package pipeline

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	invisiscanv1 "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/config"
	"github.com/Squid2333/invisiscan-ai/go/internal/ingest"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// queuedFrame 是槽里存的一份“待发帧”：帧本身、它是这次运行的第几帧、以及进槽的时刻。
// seq 是调度器自己编的号（下游用它和结果配对），at 用来算“这帧在槽里等了多久”。
type queuedFrame struct {
	frame ingest.Frame
	seq   uint64
	at    time.Time
}

// frameSlot 是一个只有一格的“信箱”：拉流那边往里放，调度这边来取。
//
// 为什么只要一格：推理比拉流慢，如果做队列，旧帧会排着队等，延迟越滚越大。
// 只留最新一格，忙的时候旧帧被直接盖掉——宁可少处理几帧，也不要处理几秒前的画面。
type frameSlot struct {
	mu          sync.Mutex
	pending     queuedFrame // 当前待发的那一帧；seq 为 0 表示槽是空的
	decoded     uint64      // 一共放进来过多少帧
	decode      durationStats
	overwritten uint64 // 其中有多少帧还没被取走就被新帧盖掉了
}

// offer 放一帧进来。拉流每解出一帧就调一次，所以绝不能阻塞：拿到锁、覆盖、走人。
func (s *frameSlot) offer(frame ingest.Frame) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.decoded++
	if frame.DecodeTime > 0 {
		s.decode.observe(frame.DecodeTime)
	}
	if s.pending.seq != 0 {
		s.overwritten++
	}
	s.pending = queuedFrame{frame: frame, seq: s.decoded, at: time.Now()}
}

// session 看一眼槽里这帧属于第几次 RTSP 连接，顺便告诉调用方槽里到底有没有东西。
func (s *frameSlot) session() (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending.frame.SessionID, s.pending.seq != 0
}

// take 把帧取走。session 对不上就不给：旧连接剩下的帧不能发给新连接建的会话，
// 否则服务端会收到上一条流的画面，时间戳和内容全对不上。
func (s *frameSlot) take(session uint64) (queuedFrame, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending.seq == 0 || s.pending.frame.SessionID != session {
		return queuedFrame{}, false
	}
	frame := s.pending
	s.pending = queuedFrame{}
	return frame, true
}

// frameSource 抽象出“能持续往外送帧的东西”：真实现是 ingest.Run（拉 RTSP），
// 测试里换成假源就能把调度逻辑单独跑起来，不需要摄像头和 FFmpeg。
type frameSource func(context.Context, func(ingest.Frame)) error

// durationStats 记录样本数、累计值和最大值，各环节可独立计算平均耗时。
type durationStats struct {
	samples uint64
	total   time.Duration
	max     time.Duration
}

// observe 累加一次耗时并更新最大值，供结束时计算平均值和峰值。
func (s *durationStats) observe(value time.Duration) {
	if s.samples == 0 || value > s.max {
		s.max = value
	}
	s.samples++
	s.total += value
}

// scheduleStats 是整轮运行攒下来的账本，循环结束后交给 RunLive 打日志。
// 数量类字段（selected/responses/decoded/overwritten）看“丢了多少、发了多少”，
// 时间类字段（slotWait/rpc）看“节拍准不准、推理多慢”，首尾字段用来算平均帧率和实际运行时长。
type scheduleStats struct {
	selected                           uint64
	responses                          uint64
	decoded                            uint64
	overwritten                        uint64
	pending                            bool
	firstSeq                           uint64
	lastSeq                            uint64
	payloadBytes                       uint64
	firstSentAt                        time.Time
	lastSentAt                         time.Time
	lastReplyAt                        time.Time
	slotWait                           durationStats
	rpc                                durationStats
	depthRPC                           durationStats
	detectionRPC                       durationStats
	decode, handoffOverhead            durationStats
	tracking, crop, databaseWrite      durationStats
	depthComputeMS, detectionComputeMS float64
	detections                         uint64
	handoffBytes                       uint64
	rpcReconnects                      uint64
	warmups                            uint64
	elapsed                            time.Duration
}

// frameExchangeStats 区分预热帧与有效推理帧，并记录两段 RPC、计算时间和转交字节数。
type frameExchangeStats struct {
	depthRPC, detectionRPC             time.Duration
	depthComputeMS, detectionComputeMS float64
	detections                         uint64
	handoffBytes                       uint64
	handoffOverhead                    time.Duration
	hasHandoffTiming                   bool
	warmedUp                           bool
	result                             *invisiscanv1.FrameResult
}

// scheduledExchange 等一帧的感知往返结束后返回统计。
type scheduledExchange func(*invisiscanv1.FrameRequest) (frameExchangeStats, error)

// scheduledOpener 为指定 RTSP 会话建流，返回逐帧调用函数和关流函数。
type scheduledOpener func(context.Context, uint64) (scheduledExchange, context.CancelFunc, error)

// scheduledConsumer 接收已配对的有效结果和同帧原图。epoch 在每次成功重建 RPC 后递增。
type scheduledConsumer func(context.Context, *invisiscanv1.FrameRequest, *invisiscanv1.FrameResult, ingest.ClockSource, uint64) error

// runScheduled 通过早期 Perceive 接口运行同一套最新帧调度。
func runScheduled(ctx context.Context, cfg config.Config, source frameSource,
	client invisiscanv1.PerceptionServiceClient, logger *slog.Logger) (scheduleStats, error) {
	return runScheduledWith(ctx, cfg, source, legacyScheduledOpener(cfg, client, logger), logger, nil)
}

// legacyScheduledOpener 把单条 Perceive 流接到通用调度器，每次调用只往返一帧。
func legacyScheduledOpener(cfg config.Config, client invisiscanv1.PerceptionServiceClient, logger *slog.Logger) scheduledOpener {
	return func(ctx context.Context, session uint64) (scheduledExchange, context.CancelFunc, error) {
		stream, closeStream, err := startScheduledStream(ctx, cfg, session, client, logger)
		if err != nil {
			return nil, nil, err
		}
		return func(frame *invisiscanv1.FrameRequest) (frameExchangeStats, error) {
			_, err := perceiveFrame(stream, frame)
			return frameExchangeStats{}, err
		}, closeStream, nil
	}
}

// runScheduledWith 并行拉流和调度，拉流端持续把最新帧放进单槽。
// 调度结束后先取消拉流，再等待拉流端退出并读取槽的最终计数。
func runScheduledWith(ctx context.Context, cfg config.Config, source frameSource,
	open scheduledOpener, logger *slog.Logger, consume scheduledConsumer) (scheduleStats, error) {
	started := time.Now()
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	slot := &frameSlot{}
	sourceDone := make(chan error, 1)
	go func() {
		err := source(runCtx, slot.offer)
		sourceDone <- err
		cancel()
	}()

	stats, err := dispatchFrames(runCtx, cfg, slot, open, logger, consume)
	cancel()
	sourceErr := <-sourceDone
	stats.decoded, stats.overwritten = slot.decoded, slot.overwritten
	stats.decode = slot.decode
	stats.pending = slot.pending.seq != 0
	stats.elapsed = time.Since(started)
	if sourceErr != nil {
		return stats, fmt.Errorf("读取真实帧: %w", sourceErr)
	}
	return stats, err
}

// dispatchFrames 是调度器的主循环：按固定节拍醒来，从槽里取最新帧，发给感知服务，等结果。
//
// 关键点只有一句：**发帧的节奏由定时器控制，取帧永远是“当前最新的那一帧”**。
// 这样推理变慢时不会积压，只会丢帧——测量的 overwritten 就是丢了多少。
//
// RTSP 重连后建新会话。双服务模式中任一 RPC 中断时也一起重建两条流，
// 并取当时最新的帧重新预热。
func dispatchFrames(ctx context.Context, cfg config.Config, slot *frameSlot,
	open scheduledOpener, logger *slog.Logger, consume scheduledConsumer) (scheduleStats, error) {
	var stats scheduleStats
	var exchange scheduledExchange
	var closeStream context.CancelFunc
	defer func() {
		if closeStream != nil {
			closeStream()
		}
	}()
	var activeSession uint64
	var epoch uint64
	// 帧间隔向上取整：除以 8 得 125ms 正好；万一是 7 或 9 fps，向上取整能保证不超过配置上限。
	period := (time.Second + time.Duration(cfg.PerceptionMaxFPS) - 1) / time.Duration(cfg.PerceptionMaxFPS)
	// 初始为 0 的定时器会立刻触发一次，让第一帧不用干等一个周期。
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return stats, nil
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return stats, nil
		}
		// 先问槽里有没有帧、是哪个会话的。空槽就等下一拍，别空转烧 CPU。
		session, ok := slot.session()
		if !ok {
			timer.Reset(period)
			continue
		}
		// 第一次发帧、或者拉流重连换了会话，才需要建流；同一会话内复用这条流，
		// 省掉每帧都握手的开销。
		if exchange == nil || session != activeSession {
			if closeStream != nil {
				closeStream()
			}
			var err error
			exchange, closeStream, err = open(ctx, session)
			if err != nil {
				if ctx.Err() != nil {
					return stats, nil
				}
				return stats, err
			}
			activeSession = session
			epoch++
		}
		// 建流也可能耗时，等服务就绪后再取帧；若此时源已重连，重新建流。
		queued, ok := slot.take(activeSession)
		if !ok {
			timer.Reset(0)
			continue
		}
		stats.selected++
		// FrameSeq 用调度器自己编的号，不用 RTSP 序号：后者会回绕、丢包时会跳号，
		// 拿它和回包配对容易对不上。FrameTime 保留原始帧时间，不重新取 now。
		frame := &invisiscanv1.FrameRequest{
			FrameSeq: queued.seq, FrameTime: timestamppb.New(queued.frame.Time),
			Image: &invisiscanv1.Image{
				Encoding: invisiscanv1.Image_ENCODING_RAW_BGR24, Data: queued.frame.BGR,
				Width: int32(queued.frame.Width), Height: int32(queued.frame.Height),
			},
		}
		request := frameMessage(frame)
		// 发之前先在本地量一遍字节数：超限直接给出明确错误，
		// 比等着 gRPC 回一个 ResourceExhausted 更好定位。
		if size := proto.Size(request); size > cfg.MaxMessageBytes {
			return stats, fmt.Errorf("帧 %d 的感知请求为 %d 字节，超过 %d 字节限制", frame.FrameSeq, size, cfg.MaxMessageBytes)
		}
		started := time.Now()
		stages, err := exchange(frame)
		if err != nil {
			if ctx.Err() != nil {
				return stats, nil
			}
			if cfg.DepthTarget != "" && isRealtimeDisconnect(err) {
				logger.Warn("感知流中断，将重建深度和检测会话", "frame_seq", frame.FrameSeq, "error", err)
				closeStream()
				exchange, closeStream = nil, nil
				stats.rpcReconnects++
				timer.Reset(max(0, time.Until(started.Add(period))))
				continue
			}
			return stats, err
		}
		if stages.warmedUp {
			stats.warmups++
			timer.Reset(max(0, time.Until(started.Add(period))))
			continue
		}
		stats.responses++
		// 统计只在真正拿到结果之后才记：失败的那次不进吞吐，也不算进平均耗时。
		if stats.responses == 1 {
			stats.firstSeq = frame.FrameSeq
			stats.firstSentAt = started
		}
		stats.lastSeq = frame.FrameSeq
		stats.lastSentAt = started
		stats.lastReplyAt = time.Now()
		stats.payloadBytes += uint64(len(frame.Image.Data))
		stats.handoffBytes += stages.handoffBytes
		if stages.hasHandoffTiming {
			stats.handoffOverhead.observe(stages.handoffOverhead)
		}
		stats.depthRPC.observe(stages.depthRPC)
		stats.detectionRPC.observe(stages.detectionRPC)
		stats.depthComputeMS += stages.depthComputeMS
		stats.detectionComputeMS += stages.detectionComputeMS
		stats.detections += stages.detections
		stats.slotWait.observe(started.Sub(queued.at))
		stats.rpc.observe(stats.lastReplyAt.Sub(started))
		if consume != nil {
			if err := consume(ctx, frame, stages.result, queued.frame.ClockSource, epoch); err != nil {
				return stats, fmt.Errorf("处理帧 %d 的事件与轨迹: %w", frame.FrameSeq, err)
			}
		}
		// 下一拍从“实际发送时刻”开始算，而不是从上一次定时的时刻。
		// 这样慢请求结束后不会补发一串积攒的节拍，帧率只会降、不会突然冲高。
		timer.Reset(max(0, time.Until(started.Add(period))))
	}
}

// startScheduledStream 为“一次 RTSP 连接”新建一条感知会话，stream_id 里带上会话号。
//
// 为什么重连就换 stream_id：服务端按 stream_id 区分会话，复用同一个 id 会让重连前后的帧
// 落进同一条会话里，而重连可能换了分辨率或参数，混在一起时间戳和尺寸都对不上。
//
// 返回值多带一个 CancelFunc，调用方哪天不想要这条流了直接 cancel，不用记着关流。
// 建流全过程还受 StartupTimeout 限制：服务端不响应时会自动放开，不至于卡死在这里。
func startScheduledStream(ctx context.Context, cfg config.Config, session uint64,
	client invisiscanv1.PerceptionServiceClient, logger *slog.Logger) (*perceptionStream, context.CancelFunc, error) {
	streamCtx, closeStream := context.WithCancel(ctx)
	startup, cancelStartup := context.WithTimeout(ctx, cfg.StartupTimeout)
	defer cancelStartup()
	// 到点就自动取消 streamCtx，相当于给这次建流上了一道硬闸。
	stopStartup := context.AfterFunc(startup, closeStream)
	defer stopStartup()

	id := fmt.Sprintf("%s/rtsp/%d", cfg.InstanceID, session)
	stream, err := openPerception(streamCtx, client, id)
	if err != nil {
		closeStream()
		return nil, nil, err
	}
	ready := stream.ready
	// 服务端必须回一份像样的生效配置：stream_id 得是我们给的那个，
	// 检测和深度模型都得报出名字。缺一样的会话不能用来发帧。
	if ready.GetEffectiveConfig().GetStreamId() != id || ready.DetectorModel == "" || ready.DepthModel == "" {
		closeStream()
		return nil, nil, fmt.Errorf("Perceive 会话 %s 返回的生效配置或模型标识不完整", id)
	}
	logger.Info("感知会话已就绪", "stream_id", id, "detector_model", ready.DetectorModel,
		"depth_model", ready.DepthModel, "reid_dim", ready.ReidDim, "effective_config", ready.EffectiveConfig)
	return stream, closeStream, nil
}

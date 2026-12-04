package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"

	pb "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/config"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// realtimeOpener 校验相机 ROI，并创建供调度器建流的函数。
// 每次建流都为深度和检测分配同一个取消信号，两个阶段一起重建时序状态。
func realtimeOpener(cfg config.Config, depth pb.DepthServiceClient, detection pb.PersonDetectionServiceClient,
	logger *slog.Logger) (scheduledOpener, error) {
	detectionConfig, err := detectionStreamConfig(cfg.DetectionROI)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, session uint64) (scheduledExchange, context.CancelFunc, error) {
		id := fmt.Sprintf("%s/rtsp/%d", cfg.InstanceID, session)
		streamCtx, closeStream := context.WithCancel(ctx)
		startup := time.AfterFunc(cfg.StartupTimeout, closeStream)
		defer startup.Stop()

		// 一对 RPC 共用取消信号，任一段中断时，两边的时序状态一起释放。
		detectConfig := proto.CloneOf(detectionConfig)
		detectConfig.StreamId = id
		streams, err := openRealtime(streamCtx, depth, detection, detectConfig, logger)
		if err != nil {
			closeStream()
			return nil, nil, err
		}
		return func(frame *pb.FrameRequest) (frameExchangeStats, error) {
			// 单帧超时覆盖两段 RPC。超时后取消整对会话，由调度器重新建流。
			timeout := time.AfterFunc(cfg.InferenceTimeout, closeStream)
			defer timeout.Stop()
			return streams.exchange(frame, cfg.MaxMessageBytes)
		}, closeStream, nil
	}, nil
}

// detectionStreamConfig 将原图 ROI 坐标转为建流配置，并区分使用服务端默认值和显式关闭。
func detectionStreamConfig(raw string) (*pb.PersonDetectionStreamConfig, error) {
	cfg := &pb.PersonDetectionStreamConfig{}
	raw = strings.TrimSpace(raw)
	switch raw {
	case "":
		return cfg, nil
	case "off":
		cfg.RoiSelection = &pb.PersonDetectionStreamConfig_DisableRoi{DisableRoi: true}
		return cfg, nil
	}
	parts := strings.Split(raw, ",")
	if len(parts) != 4 {
		return nil, fmt.Errorf("detection_roi 必须为 x1,y1,x2,y2 或 off")
	}
	var p [4]float32
	for i, part := range parts {
		value, err := strconv.ParseFloat(strings.TrimSpace(part), 32)
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
			return nil, fmt.Errorf("detection_roi 坐标无效: %q", part)
		}
		p[i] = float32(value)
	}
	if p[0] >= p[2] || p[1] >= p[3] {
		return nil, fmt.Errorf("detection_roi 必须有正的宽和高")
	}
	cfg.RoiSelection = &pb.PersonDetectionStreamConfig_Roi{Roi: &pb.BBox{X1: p[0], Y1: p[1], X2: p[2], Y2: p[3]}}
	return cfg, nil
}

// realtimeStreams 保存同一次 RTSP 会话的两条 RPC 流及深度预热进度。
type realtimeStreams struct {
	depth     pb.DepthService_EstimateDepthClient
	detection pb.PersonDetectionService_DetectPeopleClient
	warmedUp  bool
}

// openRealtime 依次完成深度和检测握手，确认两边回传的会话标识和模型名。
func openRealtime(ctx context.Context, depth pb.DepthServiceClient, detection pb.PersonDetectionServiceClient,
	detectConfig *pb.PersonDetectionStreamConfig, logger *slog.Logger) (realtimeStreams, error) {
	var streams realtimeStreams
	id := detectConfig.StreamId
	ds, err := depth.EstimateDepth(ctx, grpc.WaitForReady(true))
	if err != nil {
		return streams, fmt.Errorf("建立深度流: %w", err)
	}
	if err := ds.Send(&pb.EstimateDepthRequest{Payload: &pb.EstimateDepthRequest_Config{
		Config: &pb.DepthStreamConfig{StreamId: id},
	}}); err != nil {
		return streams, fmt.Errorf("发送深度配置: %w", err)
	}
	dr, err := ds.Recv()
	if err != nil {
		return streams, fmt.Errorf("接收深度配置: %w", err)
	}
	dReady := dr.GetReady()
	if dReady.GetConfig().GetStreamId() != id || dReady.GetModel() == "" {
		return streams, fmt.Errorf("深度服务返回无效会话配置")
	}

	ps, err := detection.DetectPeople(ctx, grpc.WaitForReady(true))
	if err != nil {
		return streams, fmt.Errorf("建立检测流: %w", err)
	}
	if err := ps.Send(&pb.DetectPeopleRequest{Payload: &pb.DetectPeopleRequest_Config{Config: detectConfig}}); err != nil {
		return streams, fmt.Errorf("发送检测配置: %w", err)
	}
	pr, err := ps.Recv()
	if err != nil {
		return streams, fmt.Errorf("接收检测配置: %w", err)
	}
	pReady := pr.GetReady()
	if pReady.GetConfig().GetStreamId() != id || pReady.GetModel() == "" {
		return streams, fmt.Errorf("检测服务返回无效会话配置")
	}
	logger.Info("深度和检测会话已就绪", "stream_id", id, "depth_model", dReady.Model,
		"detector_model", pReady.Model, "reid_dim", pReady.ReidDim,
		"depth_config", dReady.Config, "detection_config", pReady.Config)
	return realtimeStreams{depth: ds, detection: ps}, nil
}

// exchange 完成一帧的深度计算和人体检测，核对两段回包的帧号与时间戳。
// 首帧由深度服务预热并单独计数，后续帧才会转交给检测服务。
func (s *realtimeStreams) exchange(frame *pb.FrameRequest, maxBytes int) (frameExchangeStats, error) {
	var stats frameExchangeStats
	start := time.Now()
	// Send 返回 EOF 时继续读回包，以取得服务端关闭流时的具体状态。
	err := s.depth.Send(&pb.EstimateDepthRequest{Payload: &pb.EstimateDepthRequest_Frame{Frame: frame}})
	if err != nil && !errors.Is(err, io.EOF) {
		return stats, fmt.Errorf("发送深度帧 %d: %w", frame.FrameSeq, err)
	}
	reply, err := s.depth.Recv()
	if err != nil {
		return stats, fmt.Errorf("接收深度帧 %d: %w", frame.FrameSeq, err)
	}
	stats.depthRPC = time.Since(start)
	depth := reply.GetResult()
	if depth == nil || !sameFrame(frame, depth.FrameSeq, depth.FrameTime) {
		return stats, fmt.Errorf("深度回包与帧 %d 不匹配", frame.FrameSeq)
	}
	if depth.WarmedUp != !s.warmedUp {
		return stats, fmt.Errorf("深度帧 %d 的预热标记不符合会话顺序", frame.FrameSeq)
	}
	if depth.WarmedUp {
		s.warmedUp = true
		stats.warmedUp = true
		return stats, nil
	}
	stats.depthComputeMS = float64(depth.GetTimings().GetTotalMs())
	request := &pb.DetectPeopleRequest{Payload: &pb.DetectPeopleRequest_Frame{Frame: depth}}
	if size := proto.Size(request); size > maxBytes {
		return stats, fmt.Errorf("检测帧 %d 的请求为 %d 字节，超过 %d 字节限制", frame.FrameSeq, size, maxBytes)
	}
	stats.handoffBytes = uint64(len(depth.GetImage().GetData()) + len(depth.DepthF32Le))
	start = time.Now()
	err = s.detection.Send(request)
	if err != nil && !errors.Is(err, io.EOF) {
		return stats, fmt.Errorf("发送检测帧 %d: %w", frame.FrameSeq, err)
	}
	detection, err := s.detection.Recv()
	if err != nil {
		return stats, fmt.Errorf("接收检测帧 %d: %w", frame.FrameSeq, err)
	}
	stats.detectionRPC = time.Since(start)
	result := detection.GetResult()
	if result == nil || !sameFrame(frame, result.FrameSeq, result.FrameTime) {
		return stats, fmt.Errorf("检测回包与帧 %d 不匹配", frame.FrameSeq)
	}
	stats.detectionComputeMS = float64(result.GetTimings().GetTotalMs())
	// 两次 RPC 墙钟耗时扣掉服务端记录的处理耗时，剩余包含传输、编解码和调度。
	if depth.GetTimings() != nil && result.GetTimings() != nil {
		compute := time.Duration((stats.depthComputeMS + stats.detectionComputeMS) * float64(time.Millisecond))
		stats.handoffOverhead = stats.depthRPC + stats.detectionRPC - compute
		stats.hasHandoffTiming = true
	}
	stats.detections = uint64(len(result.Detections))
	stats.result = result
	return stats, nil
}

// sameFrame 用原始帧号和带纳秒的时间戳确认回包属于同一帧。
func sameFrame(frame *pb.FrameRequest, seq uint64, timestamp *timestamppb.Timestamp) bool {
	return seq == frame.FrameSeq && timestamp != nil && proto.Equal(frame.FrameTime, timestamp)
}

// isRealtimeDisconnect 判断错误是否属于流结束、连接不可用或 RPC 超时等重建条件。
func isRealtimeDisconnect(err error) bool {
	switch status.Code(err) {
	case codes.Unavailable, codes.Canceled, codes.DeadlineExceeded:
		return true
	default:
		return errors.Is(err, io.EOF)
	}
}

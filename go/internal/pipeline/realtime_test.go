package pipeline

import (
	"context"
	"io"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/config"
	"github.com/Squid2333/invisiscan-ai/go/internal/ingest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

type recordingDepth struct {
	pb.UnimplementedDepthServiceServer
	connections atomic.Int32
	warmedSeq   atomic.Uint64
}

func (d *recordingDepth) EstimateDepth(stream pb.DepthService_EstimateDepthServer) error {
	request, err := stream.Recv()
	if err != nil {
		return err
	}
	d.connections.Add(1)
	if err := stream.Send(&pb.EstimateDepthResponse{Payload: &pb.EstimateDepthResponse_Ready{
		Ready: &pb.DepthStreamReady{Config: request.GetConfig(), Model: "test-depth"},
	}}); err != nil {
		return err
	}
	first := true
	for {
		request, err := stream.Recv()
		if err != nil {
			return err
		}
		frame := request.GetFrame()
		result := &pb.DepthFrameResult{FrameSeq: frame.FrameSeq, FrameTime: frame.FrameTime}
		if first {
			result.WarmedUp = true
			d.warmedSeq.Store(frame.FrameSeq)
		} else {
			result.Image = frame.Image
			result.DepthF32Le = make([]byte, 4)
			result.ScaleW, result.ScaleH = 1, 1
		}
		first = false
		if err := stream.Send(&pb.EstimateDepthResponse{Payload: &pb.EstimateDepthResponse_Result{Result: result}}); err != nil {
			return err
		}
	}
}

type droppingDetector struct {
	pb.UnimplementedPersonDetectionServiceServer
	connections atomic.Int32
	depth       *recordingDepth
}

func (d *droppingDetector) DetectPeople(stream pb.PersonDetectionService_DetectPeopleServer) error {
	request, err := stream.Recv()
	if err != nil {
		return err
	}
	connection := d.connections.Add(1)
	cfg := request.GetConfig()
	if cfg.GetRoi().GetX1() != 1 || cfg.GetRoi().GetY2() != 4 {
		return status.Error(codes.InvalidArgument, "ROI 未传到检测流")
	}
	if err := stream.Send(&pb.DetectPeopleResponse{Payload: &pb.DetectPeopleResponse_Ready{
		Ready: &pb.PersonDetectionStreamReady{Config: cfg, Model: "test-detector"},
	}}); err != nil {
		return err
	}
	for {
		request, err := stream.Recv()
		if err != nil {
			return err
		}
		if connection == 1 {
			return status.Error(codes.Unavailable, "模拟检测进程断开")
		}
		f := request.GetFrame()
		if f.WarmedUp || f.FrameSeq <= d.depth.warmedSeq.Load() || len(f.DepthF32Le) != 4 ||
			f.FrameTime.AsTime() != time.Unix(1, int64(f.FrameSeq)).UTC() {
			return status.Error(codes.InvalidArgument, "同帧数据未对齐")
		}
		if err := stream.Send(&pb.DetectPeopleResponse{Payload: &pb.DetectPeopleResponse_Result{
			Result: &pb.FrameResult{FrameSeq: f.FrameSeq, FrameTime: f.FrameTime},
		}}); err != nil {
			return err
		}
	}
}

func TestRealtimeScheduleRebuildsBothStreams(t *testing.T) {
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	depth := &recordingDepth{}
	detection := &droppingDetector{depth: depth}
	pb.RegisterDepthServiceServer(server, depth)
	pb.RegisterPersonDetectionServiceServer(server, detection)
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///realtime",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	cfg := config.Config{InstanceID: "test", DepthTarget: "depth", DetectionROI: "1,2,3,4",
		PerceptionMaxFPS: 100, MaxMessageBytes: 1 << 20, StartupTimeout: time.Second, InferenceTimeout: time.Second}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	open, err := realtimeOpener(cfg, pb.NewDepthServiceClient(conn), pb.NewPersonDetectionServiceClient(conn), logger)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	var consumed uint64
	epochs := map[uint64]bool{}
	stats, err := runScheduledWith(ctx, cfg, func(ctx context.Context, offer func(ingest.Frame)) error {
		ticker := time.NewTicker(4 * time.Millisecond)
		defer ticker.Stop()
		for seq := int64(1); ; seq++ {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				offer(ingest.Frame{SessionID: 1, Time: time.Unix(1, seq).UTC(), Width: 1, Height: 1,
					BGR: []byte{1, 2, 3}, ClockSource: ingest.ClockRTCP})
			}
		}
	}, open, logger, func(_ context.Context, frame *pb.FrameRequest, result *pb.FrameResult, clock ingest.ClockSource, epoch uint64) error {
		if result == nil || !sameFrame(frame, result.FrameSeq, result.FrameTime) ||
			len(frame.Image.Data) != 3 || clock != ingest.ClockRTCP {
			t.Fatalf("FSM 回调未收到同帧原图、检测回包和时钟来源：%v %v %s", frame, result, clock)
		}
		consumed++
		epochs[epoch] = true
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if depth.connections.Load() != 2 || detection.connections.Load() != 2 ||
		stats.rpcReconnects != 1 || stats.warmups != 2 || stats.responses < 2 ||
		stats.handoffBytes != 7*stats.responses || consumed != stats.responses || epochs[1] || !epochs[2] {
		t.Fatalf("未能重建两个流并恢复同帧转交: %+v, depth=%d detection=%d",
			stats, depth.connections.Load(), detection.connections.Load())
	}
}

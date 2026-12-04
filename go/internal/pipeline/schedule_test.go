package pipeline

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	invisiscanv1 "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/config"
	"github.com/Squid2333/invisiscan-ai/go/internal/ingest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type receivedFrame struct {
	id    string
	frame *invisiscanv1.FrameRequest
}

// gatedPerception 是测试用的假感知服务：收到帧先塞进 channel 给测试看，
// 然后卡在 release 上不动——这样测试就能“按住”推理，制造调度器忙时被覆盖的场景。
type gatedPerception struct {
	invisiscanv1.UnimplementedPerceptionServiceServer
	received chan receivedFrame
	release  chan struct{}
}

func (s *gatedPerception) Perceive(stream invisiscanv1.PerceptionService_PerceiveServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	cfg := first.GetConfig()
	if err := stream.Send(&invisiscanv1.PerceiveResponse{Payload: &invisiscanv1.PerceiveResponse_Ready{
		Ready: &invisiscanv1.SessionReady{EffectiveConfig: cfg, DetectorModel: "mock-detector", DepthModel: "mock-depth"},
	}}); err != nil {
		return err
	}
	for {
		request, err := stream.Recv()
		if err != nil {
			return err
		}
		frame := request.GetFrame()
		select {
		case s.received <- receivedFrame{id: cfg.GetStreamId(), frame: frame}:
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
		select {
		case <-s.release:
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
		if err := stream.Send(&invisiscanv1.PerceiveResponse{Payload: &invisiscanv1.PerceiveResponse_Result{
			Result: &invisiscanv1.FrameResult{FrameSeq: frame.FrameSeq, FrameTime: frame.FrameTime},
		}}); err != nil {
			return err
		}
	}
}

// TestScheduleLatestFrameWhilePerceptionIsBusy 验证调度器的核心承诺：
// 推理卡住时，槽里只留最新一帧，旧的中途帧被覆盖丢弃，且恢复后发的是最新的那帧。
// 顺带覆盖“拉流重连换 session 后要重建感知流”和“发送间隔不小于 125ms”两件事。
func TestScheduleLatestFrameWhilePerceptionIsBusy(t *testing.T) {
	listener := bufconn.Listen(1 << 20)
	grpcServer := grpc.NewServer()
	service := &gatedPerception{received: make(chan receivedFrame), release: make(chan struct{}, 2)}
	invisiscanv1.RegisterPerceptionServiceServer(grpcServer, service)
	go grpcServer.Serve(listener)
	t.Cleanup(grpcServer.Stop)
	conn, err := grpc.NewClient("passthrough:///scheduler-test",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cfg := config.Config{InstanceID: "site-a", PerceptionMaxFPS: 8, MaxMessageBytes: 16 << 20, StartupTimeout: time.Second}
	slot := &frameSlot{}
	base := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	offer := func(index int, session uint64) {
		slot.offer(ingest.Frame{Time: base.Add(time.Duration(index) * 40 * time.Millisecond),
			Width: 1, Height: 1, BGR: []byte{byte(index), 0, 0}, SessionID: session})
	}
	verify := func(index int, session uint64) {
		t.Helper()
		select {
		case got := <-service.received:
			frame := got.frame
			if got.id != fmt.Sprintf("site-a/rtsp/%d", session) || frame.GetFrameSeq() != uint64(index) ||
				!frame.GetFrameTime().AsTime().Equal(base.Add(time.Duration(index)*40*time.Millisecond)) ||
				len(frame.GetImage().GetData()) != 3 || frame.GetImage().GetData()[0] != byte(index) {
				t.Fatalf("收到错误的会话或帧: %s / %v", got.id, frame)
			}
		case <-ctx.Done():
			t.Fatalf("等待帧 %d: %v", index, ctx.Err())
		}
	}
	offer(1, 1)
	var stats scheduleStats
	var dispatchErr error
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var worker sync.WaitGroup
	worker.Add(1)
	go func() {
		defer worker.Done()
		open := legacyScheduledOpener(cfg, invisiscanv1.NewPerceptionServiceClient(conn), logger)
		stats, dispatchErr = dispatchFrames(ctx, cfg, slot, open, logger, nil)
	}()
	defer func() {
		cancel()
		worker.Wait()
	}()

	verify(1, 1)
	offer(2, 1)
	offer(3, 1)
	offer(4, 1)
	service.release <- struct{}{}
	verify(4, 1)
	offer(5, 2)
	service.release <- struct{}{}
	verify(5, 2)
	cancel()
	worker.Wait()
	if dispatchErr != nil || stats.selected != 3 || stats.responses != 2 || slot.decoded != 5 || slot.overwritten != 2 {
		t.Fatalf("调度统计不符: %+v，解码 %d，覆盖 %d，错误 %v", stats, slot.decoded, slot.overwritten, dispatchErr)
	}
	if gap := stats.lastSentAt.Sub(stats.firstSentAt); gap < 125*time.Millisecond {
		t.Fatalf("发送间隔 %v 小于 125 毫秒", gap)
	}
}

// TestPythonPerceptionTransports 是跟真实 Python mock 服务对接口的测试，分 TCP / Unix socket 两轮。
// 它验证三件事：建流时拿到的会话信息对不对、1440×2560 的合法帧能不能过、
// 2400×2400（约 16.5 MB）是否会被服务端按消息上限拒掉（ResourceExhausted）。
// 两个端点都从环境变量取，没配就跳过，所以默认跑测试时不会误报。
func TestPythonPerceptionTransports(t *testing.T) {
	const maxBytes = 16 << 20
	targets := map[string]string{
		"tcp":  os.Getenv("INVISISCAN_TEST_PERCEPTION_TARGET"),
		"unix": os.Getenv("INVISISCAN_TEST_PERCEPTION_SOCKET"),
	}
	for name, target := range targets {
		t.Run(name, func(t *testing.T) {
			if target == "" {
				t.Skip("未配置 Python mock 测试端点")
			}
			if name == "unix" {
				target = "unix://" + target
			}
			// 客户端放行超限测试帧，以便验证 Python 服务端的接收上限。
			conn, err := NewPerceptionConnection(target, 2*maxBytes)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			stream, err := openPerception(ctx, invisiscanv1.NewPerceptionServiceClient(conn), "transport-test")
			if err != nil {
				t.Fatal(err)
			}
			if stream.ready.GetDetectorModel() != "mock-detector" || stream.ready.GetDepthModel() != "mock-depth" ||
				stream.ready.GetEffectiveConfig().GetStreamId() != "transport-test" {
				t.Fatalf("感知服务返回的会话信息不符: %v", stream.ready)
			}
			for i, resolution := range [][2]int32{{1440, 2560}, {2364, 2365}, {2400, 2400}} {
				width, height := resolution[0], resolution[1]
				frame := &invisiscanv1.FrameRequest{
					FrameSeq: uint64(i + 1), FrameTime: timestamppb.Now(),
					Image: &invisiscanv1.Image{Encoding: invisiscanv1.Image_ENCODING_RAW_BGR24,
						Width: width, Height: height, Data: make([]byte, int(width)*int(height)*3)},
				}
				_, err := perceiveFrame(stream, frame)
				want := codes.OK
				if width == 2400 {
					want = codes.ResourceExhausted
				}
				if status.Code(err) != want {
					t.Fatalf("%d×%d 的响应期望 %s，得到 %v", width, height, want, err)
				}
			}
		})
	}
}

package pipeline

import (
	"bytes"
	"context"
	"image/jpeg"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	pb "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/config"
	"github.com/Squid2333/invisiscan-ai/go/internal/ingest"
	"github.com/Squid2333/invisiscan-ai/go/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

var stationaryWarp = []float64{1, 0, 0, 0, 1, 0}

// TestBoTSORTCrossingDepth 让两个人交叉并交换检测顺序，检查深度仍属于匹配到的检测。
func TestBoTSORTCrossingDepth(t *testing.T) {
	var tracker botSortTracker
	for i, pair := range [][2]float32{{10, 48}, {20, 38}, {29, 28}, {38, 0}, {48, 18}, {58, 8}} {
		a := personResult(pair[0], .95, float32(10+i), []float32{1, 0})
		b := personResult(pair[1], .95, float32(20+i), []float32{0, 1})
		var detections []*pb.Detection
		switch i {
		case 1, 2, 4:
			detections = []*pb.Detection{personResult(200, .08, 99, nil), b, a}
		case 3:
			detections = []*pb.Detection{a}
		default:
			detections = []*pb.Detection{a, b}
		}
		output, removed := tracker.Update(&pb.FrameResult{Detections: detections, GmcWarp: stationaryWarp})
		if len(removed) != 0 || len(output) != 2 && i != 3 || len(output) != 1 && i == 3 {
			t.Fatalf("第 %d 帧的交叉轨迹状态不符：%+v %v", i+1, output, removed)
		}
		if output[0].ID != 1 || output[0].Depth != float32(10+i) ||
			i != 3 && (output[1].ID != 2 || output[1].Depth != float32(20+i)) {
			t.Fatalf("第 %d 帧的行人 ID 或匹配深度不符：%+v", i+1, output)
		}
	}
}

// TestCropBodyFromOriginal 使用每个像素不同的原图，核对出界裁剪和 BGR 转色。
func TestCropBodyFromOriginal(t *testing.T) {
	var pixels []byte
	for i := range 12 {
		pixels = append(pixels, byte(i), byte(i+20), byte(i+40))
	}
	image := &pb.Image{Width: 4, Height: 3, Data: pixels}
	got := cropBody(image, store.Point{BBoxX: -1, BBoxY: 1, BBoxW: 3, BBoxH: 8})
	if got.Rect.Dx() != 2 || got.Rect.Dy() != 2 ||
		!bytes.Equal(got.Pix, []byte{44, 24, 4, 255, 45, 25, 5, 255, 48, 28, 8, 255, 49, 29, 9, 255}) {
		t.Fatalf("原图裁剪不符：%v %v", got.Rect, got.Pix)
	}
	if got := cropBody(image, store.Point{BBoxX: -8, BBoxY: 1, BBoxW: 1, BBoxH: 1}); got != nil {
		t.Fatal("裁剪区域完全在原图之外时不应产出小图")
	}
}

// TestRealtimeFSMPostgres 用真实调度器、Go 跟踪器和 PostgreSQL 验证落库。
func TestRealtimeFSMPostgres(t *testing.T) {
	if os.Getenv("INVISISCAN_TESTCONTAINERS") != "1" {
		t.Skip("设 INVISISCAN_TESTCONTAINERS=1 运行 PostgreSQL 实时 FSM 测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	dsn, pool := startRecoveryPostgres(t, ctx, root)
	t.Run("低分重置缺席、确认存图和丢失", func(t *testing.T) {
		camera := recoveryCamera(t, ctx, pool, "realtime-fsm")
		cfg := scriptedConfig(dsn.String(), camera, t.TempDir(), 20)
		data := realtimeSamples()
		var eventID int64
		runScriptedFSM(t, ctx, cfg, data, postTrackOptions{}, func(seq uint64) {
			switch seq {
			case 2, 5:
				if got := readReplayRows(t, ctx, pool, camera); got != (replayRows{}) {
					t.Fatalf("第 %d 帧发送前不应有确认轨迹或事件：%+v", seq, got)
				}
			case 6:
				if got := readReplayRows(t, ctx, pool, camera); got != (replayRows{events: 1, tracks: 2, points: 6}) {
					t.Fatalf("第三次输出后应确认两条轨迹并补写各自的三个点：%+v", got)
				}
				if err := pool.QueryRow(ctx, "SELECT id FROM events WHERE camera_id=$1", camera).Scan(&eventID); err != nil {
					t.Fatal(err)
				}
			case 28, 48:
				event, err := store.New(pool).GetEvent(ctx, eventID)
				if err != nil || event.Status != "open" {
					t.Fatalf("第 %d 帧发送前事件应保持开启：%+v，%v", seq, event, err)
				}
				if seq == 28 {
					if got := readReplayRows(t, ctx, pool, camera); got.ended != 2 || got.tracks != 2 {
						t.Fatalf("两个正常轨迹应在事件关闭前因超过 9 帧结束，误检不得落库：%+v", got)
					}
				}
			}
		})
		event, err := store.New(pool).GetEvent(ctx, eventID)
		if err != nil || event.Status != "closed" || event.ClosedReason == nil || *event.ClosedReason != "absence" ||
			event.EndedAt == nil || !event.EndedAt.Equal(scriptTime(8)) || !event.StartedAt.Equal(scriptTime(3)) {
			t.Fatalf("事件应按最后一次确认轨迹输出闭合：%+v，%v", event, err)
		}
		assertRealtimeTrack(t, ctx, pool, cfg.BlobRoot, eventID, 1, ingest.ClockFallbackLocal, []float32{2, 2, 2.4, 2.52, 2.52})
		assertRealtimeTrack(t, ctx, pool, cfg.BlobRoot, eventID, 2, ingest.ClockFallbackLocal, []float32{0, 0, 0, 0, 0, 0})
		matches, err := filepath.Glob(filepath.Join(cfg.BlobRoot, "tracks", "*", "body", "*.jpg"))
		if err != nil || len(matches) != 11 {
			t.Fatalf("应只留下 11 张已确认轨迹的裁剪图：%d，%v", len(matches), err)
		}
	})
	t.Run("跨事件轨迹归原事件并截断", func(t *testing.T) {
		camera := recoveryCamera(t, ctx, pool, "realtime-cross-event")
		cfg := scriptedConfig(dsn.String(), camera, t.TempDir(), 2)
		a := personResult(12.75, .95, 2, []float32{1, 0})
		b := personResult(100, .95, 3, []float32{0, 1})
		one, both := []*pb.Detection{a}, []*pb.Detection{a, b}
		data := []([]*pb.Detection){one, one, one, nil, nil, one, one, one, both, both, both, both}
		runScriptedFSM(t, ctx, cfg, data, postTrackOptions{}, func(seq uint64) {
			if seq == 9 {
				if got := readReplayRows(t, ctx, pool, camera); got != (replayRows{events: 1, tracks: 1, points: 3, ended: 1}) {
					t.Fatalf("恢复输出的旧 ID 不应跨事件新增记录：%+v", got)
				}
			}
		})
		if got := readReplayRows(t, ctx, pool, camera); got != (replayRows{events: 2, tracks: 2, points: 6, ended: 2}) {
			t.Fatalf("第二个事件只能登记新出现的轨迹：%+v", got)
		}
		var firstEnd, eventEnd, secondStart time.Time
		var firstReason string
		err := pool.QueryRow(ctx, `SELECT a.ended_at, e.ended_at, b.started_at, e.closed_reason
			FROM tracks a JOIN events e ON e.id=a.event_id JOIN tracks b ON b.camera_id=a.camera_id
			WHERE a.camera_id=$1 AND a.tracker_id=1 AND b.tracker_id=2`, camera).
			Scan(&firstEnd, &eventEnd, &secondStart, &firstReason)
		if err != nil || !firstEnd.Equal(scriptTime(3)) || !firstEnd.Equal(eventEnd) ||
			!secondStart.Equal(scriptTime(10)) || firstReason != "absence" {
			t.Fatalf("跨事件时间截断错误：%s %s %s %s，%v", firstEnd, eventEnd, secondStart, firstReason, err)
		}
	})
}

// scriptedConfig 只改事件缺席门限，使用同一套跟踪和写库配置。
func scriptedConfig(dsn string, camera int64, blobRoot string, absence int) config.Config {
	return config.Config{DatabaseURL: dsn, CameraID: camera, BlobRoot: blobRoot, PerceptionMaxFPS: 200,
		StartupTimeout: 8 * time.Second, MaxMessageBytes: 1 << 20, MinTrackFrames: 3,
		MaxAbsentFrames: absence, DepthEMAAlpha: .8}
}

// realtimeSamples 生成两条可确认轨迹、1～2 帧误检、遮挡和一次清零缺席计数的低分检测。
func realtimeSamples() [][]*pb.Detection {
	invalid := float32(math.NaN())
	a := func(depth float32) *pb.Detection { return personResult(12.75, .95, depth, []float32{1, 0}) }
	b := personResult(100, .95, invalid, []float32{0, 1})
	spurious := personResult(160, .94, 88, []float32{1, 0})
	low := personResult(220, .08, 99, nil)
	frames := [][]*pb.Detection{
		{low}, {a(1), b}, {low, a(2), b}, {b, a(invalid)}, {a(4), b}, {b, spurious},
		{b, personResult(197, .95, 77, []float32{0, 1}), spurious, a(3)}, {a(invalid), b},
	}
	frames = append(frames, make([][]*pb.Detection, 19)...)
	frames = append(frames, []*pb.Detection{low})
	return append(frames, make([][]*pb.Detection, 20)...)
}

// personResult 生成一个感知回包中的人框。横坐标可用小数，便于验证旧版取整规则。
func personResult(x, score, depth float32, feature []float32) *pb.Detection {
	return &pb.Detection{Box: &pb.BBox{X1: x, Y1: 10.5, X2: x + 30, Y2: 50.5},
		Score: score, Depth: depth, ReidFeature: feature}
}

// runScriptedFSM 让调度器逐帧消费脚本。每次取走才发下一张，避免测试被限帧覆盖。
func runScriptedFSM(t *testing.T, ctx context.Context, cfg config.Config, data [][]*pb.Detection, options postTrackOptions, inspect func(uint64)) {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sent := make(chan struct{}, 1)
	pixels := bytes.Repeat([]byte{7, 20, 220}, 480*160)
	source := func(ctx context.Context, offer func(ingest.Frame)) error {
		for i := range data {
			clock := ingest.ClockRTCP
			if i == 2 {
				clock = ingest.ClockFallbackLocal
			}
			offer(ingest.Frame{SessionID: 1, Width: 480, Height: 160, BGR: pixels,
				Time: scriptTime(uint64(i + 1)), ClockSource: clock})
			select {
			case <-sent:
			case <-ctx.Done():
				return nil
			}
		}
		cancel()
		return nil
	}
	open := func(context.Context, uint64) (scheduledExchange, context.CancelFunc, error) {
		return func(frame *pb.FrameRequest) (frameExchangeStats, error) {
			inspect(frame.FrameSeq)
			detections := data[frame.FrameSeq-1]
			sent <- struct{}{}
			return frameExchangeStats{result: &pb.FrameResult{
				FrameSeq: frame.FrameSeq, FrameTime: frame.FrameTime, InferWidth: 240, InferHeight: 80,
				Detections: detections, GmcWarp: stationaryWarp,
			}}, nil
		}, func() {}, nil
	}
	stats, err := runRealtimeTracked(ctx, cfg, source, open, slog.New(slog.NewTextHandler(io.Discard, nil)), options)
	if err != nil || stats.responses != uint64(len(data)) || stats.overwritten != 0 {
		t.Fatalf("实时调度未消费完整脚本：%+v，%v", stats, err)
	}
}

// scriptTime 提供可精确比较的帧时间。
func scriptTime(seq uint64) time.Time {
	return time.Unix(200, 0).UTC().Add(time.Duration(seq) * 125 * time.Millisecond)
}

// assertRealtimeTrack 核对首帧时间、深度 EMA、原图坐标及同序号的 JPEG。
func assertRealtimeTrack(t *testing.T, ctx context.Context, pool *pgxpool.Pool, root string, eventID int64, trackerID int32,
	clock ingest.ClockSource, depths []float32) {
	t.Helper()
	var trackID int64
	if err := pool.QueryRow(ctx, "SELECT id FROM tracks WHERE event_id=$1 AND tracker_id=$2", eventID, trackerID).Scan(&trackID); err != nil {
		t.Fatal(err)
	}
	s := store.New(pool)
	track, err := s.GetTrack(ctx, trackID)
	if err != nil || !track.StartedAt.Equal(scriptTime(3)) || track.EndedAt == nil || !track.EndedAt.Equal(scriptTime(8)) ||
		track.EndReason == nil || *track.EndReason != "lost" || track.ClockSource != string(clock) {
		t.Fatalf("轨迹首帧或丢失结束信息错误：%+v，%v", track, err)
	}
	points, err := s.ListTrackPoints(ctx, trackID)
	if err != nil || len(points) != len(depths) {
		t.Fatalf("轨迹点数量错误：%v，%v", points, err)
	}
	images, err := s.ListTrackImages(ctx, trackID)
	if err != nil || len(images) != len(points) {
		t.Fatalf("图像登记数量错误：%v，%v", images, err)
	}
	for i, point := range points {
		if point.Depth != depths[i] || point.Seq != int32(i) || point.BBoxW != 60 || point.BBoxH != 80 ||
			(trackerID == 1 && point.BBoxX != 24) {
			t.Fatalf("第 %d 个轨迹点的原图坐标或深度错误：%+v", i, point)
		}
		ref := images[i]
		if ref.Seq != point.Seq || ref.Kind != "body" || ref.Selected {
			t.Fatalf("裁剪图与轨迹点未对齐：%+v，%+v", point, ref)
		}
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(ref.ObjectKey)))
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := jpeg.DecodeConfig(bytes.NewReader(raw))
		if err != nil || decoded.Width != int(point.BBoxW) || decoded.Height != int(point.BBoxH) {
			t.Fatalf("JPEG 未按原图坐标裁剪：%+v，%v", decoded, err)
		}
	}
}

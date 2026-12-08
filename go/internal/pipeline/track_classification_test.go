package pipeline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	pb "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/ingest"
	"github.com/Squid2333/invisiscan-ai/go/internal/store"
	"github.com/google/uuid"
	"google.golang.org/grpc"
)

type classifyCall func(context.Context, *pb.ClassifyTrajectoryRequest) (*pb.ClassifyTrajectoryResponse, error)

func (f classifyCall) ClassifyTrajectory(ctx context.Context, req *pb.ClassifyTrajectoryRequest, _ ...grpc.CallOption) (*pb.ClassifyTrajectoryResponse, error) {
	return f(ctx, req)
}

type segmentCall func(context.Context, *pb.SegmentBodiesRequest) (*pb.SegmentBodiesResponse, error)

func (f segmentCall) SegmentBodies(ctx context.Context, req *pb.SegmentBodiesRequest, _ ...grpc.CallOption) (*pb.SegmentBodiesResponse, error) {
	return f(ctx, req)
}

func TestTrackClassificationPostgres(t *testing.T) {
	ctx, _, pool := postTrackPostgres(t)
	s := store.New(pool)
	cameraID := recoveryCamera(t, ctx, pool, "4.2-test-camera")
	root := t.TempDir()
	var source bytes.Buffer
	if err := jpeg.Encode(&source, image.NewGray(image.Rect(0, 0, 32, 36)), nil); err != nil {
		t.Fatal(err)
	}
	file := source.Bytes()
	stages := store.PostTrackStages{Ended: true}
	resultCategory := "indoor"
	classCalls, segCalls := 0, 0
	var segFailure error
	c := trackClassification{
		blobRoot: root, maxBytes: len(file)*2 + 120, timeout: 3 * time.Second,
		classifier: classifyCall(func(_ context.Context, req *pb.ClassifyTrajectoryRequest) (*pb.ClassifyTrajectoryResponse, error) {
			classCalls++
			if req.FrameWidth != 1280 || req.FrameHeight != 960 || len(req.Points) != 15 ||
				req.Points[0].X != 40 || req.Points[14].X != 54 || req.Points[0].Depth != 0 || req.Points[1].Depth != 3.3167 {
				t.Fatalf("轨迹请求未按 DB 点序号及相机画幅构造：%v", req)
			}
			return &pb.ClassifyTrajectoryResponse{Category: resultCategory, Confidence: 0.85, Probs: map[string]float32{"indoor": .85}}, nil
		}),
		segmenter: segmentCall(func(_ context.Context, req *pb.SegmentBodiesRequest) (*pb.SegmentBodiesResponse, error) {
			if len(req.Images) != 1 || req.Images[0].Width != 32 || req.Images[0].Height != 36 {
				t.Fatalf("分批图像不符：%v", req.Images)
			}
			segCalls++
			if segFailure != nil {
				return nil, segFailure
			}
			if segCalls%2 == 0 {
				return &pb.SegmentBodiesResponse{Results: []*pb.SegmentResult{{}}}, nil
			}
			return &pb.SegmentBodiesResponse{Results: []*pb.SegmentResult{{Image: req.Images[0]}}}, nil
		}),
	}
	handle := c.handler(s)

	short := seedClassificationTrack(t, ctx, s, cameraID, root, 4, nil, nil)
	lease := requirePostTrackClaim(t, ctx, s, cameraID, stages, "short")
	result, err := handle(ctx, lease)
	if err != nil || result.Status != "discarded" || classCalls != 0 || segCalls != 0 {
		t.Fatalf("短轨迹无需 RPC：%+v，%v", result, err)
	}
	if err := s.CompletePostTrack(ctx, lease, result); err != nil {
		t.Fatal(err)
	}
	requireTrackStatus(t, ctx, pool, short, "discarded")

	for _, tc := range []struct{ category, status string }{
		{"indoor", "classified"}, {"outdoor", "pending_reid"}, {"pass", "done"},
	} {
		t.Run(tc.category, func(t *testing.T) {
			resultCategory = tc.category
			segCalls = 0
			id := seedClassificationTrack(t, ctx, s, cameraID, root, 15, []int32{2, 10}, file)
			lease := requirePostTrackClaim(t, ctx, s, cameraID, stages, tc.category)
			result, err := handle(ctx, lease)
			if err != nil || segCalls != 2 {
				t.Fatalf("已分类轨迹应分两批：%d，%v", segCalls, err)
			}
			defer result.Cleanup()
			assertClassifiedSegment(t, ctx, s, id, root, false)
			if err := s.CompletePostTrack(ctx, lease, result); err != nil {
				t.Fatal(err)
			}
			requireTrackStatus(t, ctx, pool, id, tc.status)
			assertClassifiedSegment(t, ctx, s, id, root, true)
			var category string
			var confidence float32
			if err := pool.QueryRow(ctx, "SELECT category,category_confidence FROM tracks WHERE id=$1", id).
				Scan(&category, &confidence); err != nil || category != tc.category || confidence != .85 {
				t.Fatalf("分类结果：%s %f，%v", category, confidence, err)
			}
		})
	}

	t.Run("重试及提交中断", func(t *testing.T) {
		resultCategory, segCalls = "pass", 0
		id := seedClassificationTrack(t, ctx, s, cameraID, root, 15, []int32{2}, file)
		options := postTrackOptions{classifier: &c, policy: testPostTrackPolicy()}
		w := newPostTrackWorker(s, cameraID, "restart", options)
		lease := requirePostTrackClaim(t, ctx, s, cameraID, stages, "failed-rpc")
		segFailure = errors.New("分割 RPC 失败")
		if err := w.handleClaim(ctx, lease, time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		segFailure = nil
		var attempts int
		var waiting bool
		if err := pool.QueryRow(ctx, "SELECT attempts, next_attempt_at > updated_at FROM tracks WHERE id=$1", id).
			Scan(&attempts, &waiting); err != nil || attempts != 1 || !waiting {
			t.Fatalf("RPC 失败未登记退避：%d %t %v", attempts, waiting, err)
		}
		assertClassifiedSegment(t, ctx, s, id, root, false)

		postTrackExec(t, ctx, pool, "UPDATE tracks SET next_attempt_at=now() WHERE id=$1", id)
		lease = requirePostTrackClaim(t, ctx, s, cameraID, stages, "expired-before-publish")
		segCalls = 0
		expired, err := handle(ctx, lease)
		if err != nil {
			t.Fatal(err)
		}
		postTrackExec(t, ctx, pool, "UPDATE tracks SET locked_until=now() WHERE id=$1", id)
		if err := s.CompletePostTrack(ctx, lease, expired); !errors.Is(err, store.ErrPostTrackLeaseLost) {
			t.Fatalf("过期后不得发布：%v", err)
		}
		expired.Cleanup()
		track, err := s.GetTrack(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		finalPath := filepath.Join(root, "tracks", track.UUID, "seg", "00002.jpg")
		if _, err := os.Stat(finalPath); !os.IsNotExist(err) {
			t.Fatalf("租约过期时稳定键应不存在：%v", err)
		}

		lease = requirePostTrackClaim(t, ctx, s, cameraID, stages, "interrupted")
		segCalls = 0
		result, err := handle(ctx, lease)
		if err != nil {
			t.Fatal(err)
		}
		persist := result.Persist
		interrupted := errors.New("发布后事务未提交")
		result.Persist = func(ctx context.Context, tx *store.Store) error {
			if err := persist(ctx, tx); err != nil {
				return err
			}
			return interrupted
		}
		if err := s.CompletePostTrack(ctx, lease, result); !errors.Is(err, interrupted) {
			t.Fatalf("需要在发布后回滚：%v", err)
		}
		result.Cleanup()
		requireTrackStatus(t, ctx, pool, id, "ended")
		assertClassifiedSegment(t, ctx, s, id, root, false)
		if _, err := os.Stat(finalPath); err != nil {
			t.Fatalf("回滚应留下已发布的稳定键供重试复用：%v", err)
		}

		postTrackExec(t, ctx, pool, "UPDATE tracks SET locked_until=now() WHERE id=$1", id)
		lease = requirePostTrackClaim(t, ctx, s, cameraID, stages, "retried")
		if err := w.handleClaim(ctx, lease, time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if segCalls != 1 {
			t.Fatalf("已发布图片应该复用，分割调用次数 %d", segCalls)
		}
		requireTrackStatus(t, ctx, pool, id, "done")
		assertClassifiedSegment(t, ctx, s, id, root, true)
	})

	t.Run("分割图发布失败后重试", func(t *testing.T) {
		segCalls = 0
		id := seedClassificationTrack(t, ctx, s, cameraID, root, 15, []int32{2}, file)
		track, err := s.GetTrack(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(root, "tracks", track.UUID, "seg")
		options := postTrackOptions{policy: testPostTrackPolicy(), handlers: map[string]postTrackHandler{
			"ended": func(ctx context.Context, lease store.PostTrackLease) (store.PostTrackResult, error) {
				result, err := handle(ctx, lease)
				if err != nil {
					return result, err
				}
				// 暂存后阻断目标目录，验证真正的文件发布失败由 worker 记录为重试。
				return result, os.WriteFile(dir, nil, 0600)
			},
		}}
		w := newPostTrackWorker(s, cameraID, "publish-failure", options)
		lease := requirePostTrackClaim(t, ctx, s, cameraID, stages, "publish")
		if err := w.handleClaim(ctx, lease, time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		var attempts int
		var lastError string
		if err := pool.QueryRow(ctx, "SELECT attempts,last_error FROM tracks WHERE id=$1 AND status='ended'",
			id).Scan(&attempts, &lastError); err != nil || attempts != 1 || !strings.Contains(lastError, "创建分割图目录") {
			t.Fatalf("发布失败没有登记：%d，%q，%v", attempts, lastError, err)
		}
		assertClassifiedSegment(t, ctx, s, id, root, false)
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		postTrackExec(t, ctx, pool, "UPDATE tracks SET next_attempt_at=now() WHERE id=$1", id)
		lease = requirePostTrackClaim(t, ctx, s, cameraID, stages, "publish-retry")
		segCalls = 0
		w.options.handlers["ended"] = handle
		if err := w.handleClaim(ctx, lease, time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		requireTrackStatus(t, ctx, pool, id, "done")
		assertClassifiedSegment(t, ctx, s, id, root, true)
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 1 || entries[0].Name() != "00002.jpg" {
			t.Fatalf("发布重试应只有一个稳定键：%v，%v", entries, err)
		}
	})
}

func TestTrackClassificationRealServices(t *testing.T) {
	classifier, segmenter := os.Getenv("INVISISCAN_CLASSIFICATION_TARGET"), os.Getenv("INVISISCAN_SEGMENTATION_TARGET")
	source := os.Getenv("INVISISCAN_TRACK_TEST_BODY")
	if classifier == "" || segmenter == "" || source == "" {
		t.Skip("提供两个服务地址和一张历史人体 JPEG")
	}
	if !filepath.IsAbs(source) {
		source = filepath.Join("../../..", source)
	}
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	ctx, dsn, pool := postTrackPostgres(t)
	cameraID := recoveryCamera(t, ctx, pool, "4.2-real-services")
	root := t.TempDir()
	s := store.New(pool)
	id := seedClassificationTrack(t, ctx, s, cameraID, root, 20, []int32{2, 6, 10, 15, 18}, data)
	short := seedClassificationTrack(t, ctx, s, cameraID, root, 4, nil, nil)
	cfg := scriptedConfig(dsn, cameraID, root, 20)
	cfg.ClassificationTarget, cfg.SegmentationTarget, cfg.PostTrackTimeout = classifier, segmenter, 30*time.Second
	options, closeServices, err := configuredPostTrack(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer closeServices()
	run, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		_, err := runRealtimeTracked(run, cfg, func(ctx context.Context, _ func(ingest.Frame)) error {
			<-ctx.Done()
			return nil
		}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), options)
		done <- err
	}()
	defer func() {
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	requireTrackStatus(t, ctx, pool, short, "discarded")
	track, err := s.GetTrack(ctx, id)
	if err != nil || !slices.Contains([]string{"classified", "pending_reid", "done"}, track.Status) {
		t.Fatalf("分类状态：%+v，%v", track, err)
	}
	images, err := s.ListTrackImages(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, img := range images {
		if img.Kind == "seg" {
			count++
			f, err := os.Open(filepath.Join(root, filepath.FromSlash(img.ObjectKey)))
			if err != nil {
				t.Fatal(err)
			}
			_, err = jpeg.Decode(f)
			f.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if count == 0 {
		t.Fatal("真实服务没有生成分割图")
	}
	var category string
	var confidence float32
	if err := pool.QueryRow(ctx, "SELECT category,category_confidence FROM tracks WHERE id=$1", id).
		Scan(&category, &confidence); err != nil {
		t.Fatal(err)
	}
	t.Logf("20 点轨迹分类 %s（%.6f），状态 %s，分割 JPEG %d 张；4 点轨迹 discarded", category, confidence, track.Status, count)
}

func seedClassificationTrack(t *testing.T, ctx context.Context, s *store.Store, camera int64, root string,
	n int, bodySeqs []int32, body []byte) int64 {
	t.Helper()
	started := time.Now().UTC()
	track := store.ConfirmedTrack{CameraID: camera, EventUUID: uuid.NewString(), TrackUUID: uuid.NewString(),
		TrackerID: 1, StartedAt: started, ClockSource: "rtcp"}
	for i := range n {
		depth := float32(3.3167)
		if i == 0 {
			depth = 0
		}
		track.Points = append(track.Points, store.Point{Seq: int32(i), FrameTime: started.Add(time.Duration(i) * time.Second / 8),
			BBoxX: int32(40 + i), BBoxY: 120, BBoxW: 55, BBoxH: 87, Depth: depth})
	}
	for _, seq := range bodySeqs {
		key := fmt.Sprintf("tracks/%s/body/%05d.jpg", track.TrackUUID, seq)
		path := filepath.Join(root, filepath.FromSlash(key))
		if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
		track.Images = append(track.Images, store.TrackImage{Kind: "body", Seq: seq, ObjectKey: key})
	}
	created, err := s.CreateConfirmedTrack(ctx, track)
	if err != nil {
		t.Fatal(err)
	}
	ended, err := s.EndTrack(ctx, created.TrackID, "confirmed", "lost", track.Points[n-1].FrameTime)
	if err != nil || !ended {
		t.Fatalf("结束轨迹：%t，%v", ended, err)
	}
	return created.TrackID
}

func assertClassifiedSegment(t *testing.T, ctx context.Context, s *store.Store, id int64, root string, expected bool) {
	t.Helper()
	images, err := s.ListTrackImages(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var segs []store.TrackImage
	for _, img := range images {
		if img.Kind == "seg" {
			segs = append(segs, img)
		}
	}
	if !expected {
		if len(segs) != 0 {
			t.Fatalf("未提交时已登记分割图：%v", segs)
		}
		return
	}
	if len(segs) != 1 || segs[0].Seq != 2 || !sameJPEGSize(mustReadSegment(t, root, segs[0]), 32, 36) {
		t.Fatalf("分割图应只登记 seq=2 的原尺寸 JPEG：%v", segs)
	}
}

func mustReadSegment(t *testing.T, root string, image store.TrackImage) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(image.ObjectKey)))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

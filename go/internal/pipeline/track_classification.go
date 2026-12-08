package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/jpeg"
	"os"
	"path/filepath"
	"time"

	pb "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/config"
	"github.com/Squid2333/invisiscan-ai/go/internal/store"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// configuredPostTrack 分别接通分类、分割和室内识别，后处理共用租约和退避策略。
func configuredPostTrack(ctx context.Context, cfg config.Config) (postTrackOptions, func(), error) {
	options := postTrackOptions{
		// RPC 完成后给稳定键发布和数据库提交保留时间。
		policy: postTrackPolicy{
			leaseFor: cfg.PostTrackTimeout + 10*time.Second, scanEvery: time.Second,
			retryBase: 2 * time.Second, retryMax: time.Minute, maxAttempts: 5,
		},
	}
	closeClassification := func() {}
	if cfg.DatabaseURL != "" && cfg.ClassificationTarget != "" && cfg.SegmentationTarget != "" {
		classifier, err := NewPerceptionConnection(cfg.ClassificationTarget, cfg.MaxMessageBytes)
		if err != nil {
			return postTrackOptions{}, nil, fmt.Errorf("创建轨迹分类连接: %w", err)
		}
		segmenter, err := NewPerceptionConnection(cfg.SegmentationTarget, cfg.MaxMessageBytes)
		if err != nil {
			_ = classifier.Close()
			return postTrackOptions{}, nil, fmt.Errorf("创建人体分割连接: %w", err)
		}
		closeClassification = func() {
			_ = segmenter.Close()
			_ = classifier.Close()
		}
		options.classifier = &trackClassification{classifier: pb.NewTrajectoryClassificationServiceClient(classifier),
			segmenter: pb.NewBodySegmentationServiceClient(segmenter), blobRoot: cfg.BlobRoot, maxBytes: cfg.MaxMessageBytes, timeout: cfg.PostTrackTimeout}
	}
	if !cfg.FaceRecognitionEnabled {
		return options, closeClassification, nil
	}
	recognition, closeRecognition, err := configuredFaceRecognition(ctx, cfg)
	if err != nil {
		closeClassification()
		return postTrackOptions{}, nil, err
	}
	options.recognition = recognition
	return options, func() { closeRecognition(); closeClassification() }, nil
}

// trackClassification 把分类及分割视为同一个 ended 阶段，由 Go 统一保存结果。
type trackClassification struct {
	classifier pb.TrajectoryClassificationServiceClient
	segmenter  pb.BodySegmentationServiceClient
	blobRoot   string
	maxBytes   int
	timeout    time.Duration
}

// handler 在租约到期前留出提交时间，并按原轨迹点和人体图调用独立服务。
func (c *trackClassification) handler(s *store.Store) postTrackHandler {
	return func(ctx context.Context, lease store.PostTrackLease) (store.PostTrackResult, error) {
		ctx, cancel := context.WithTimeout(ctx, c.timeout)
		defer cancel()
		id := lease.TrackID
		points, err := s.ListTrackPoints(ctx, id)
		if err != nil {
			return store.PostTrackResult{}, err
		}
		if len(points) < 5 {
			return store.PostTrackResult{Status: "discarded"}, nil
		}
		track, err := s.GetTrack(ctx, id)
		if err != nil {
			return store.PostTrackResult{}, err
		}
		width, height, err := s.EnabledCameraDimensions(ctx, track.CameraID)
		if err != nil {
			return store.PostTrackResult{}, fmt.Errorf("读取相机 %d 的旋转后画幅: %w", track.CameraID, err)
		}
		request := &pb.ClassifyTrajectoryRequest{FrameWidth: width, FrameHeight: height,
			Points: make([]*pb.TrajectoryPoint, 0, len(points))}
		for _, p := range points {
			request.Points = append(request.Points, &pb.TrajectoryPoint{
				X: float32(p.BBoxX), Y: float32(p.BBoxY), W: float32(p.BBoxW), H: float32(p.BBoxH), Depth: p.Depth,
			})
		}
		category, err := c.classifier.ClassifyTrajectory(ctx, request)
		if err != nil {
			return store.PostTrackResult{}, fmt.Errorf("分类轨迹 %d: %w", id, err)
		}
		var next string
		switch category.GetCategory() {
		case "indoor":
			next = "classified"
		case "outdoor":
			next = "pending_reid"
		case "pass":
			next = "done"
		default:
			return store.PostTrackResult{}, fmt.Errorf("轨迹 %d 的分类无效: %q", id, category.GetCategory())
		}
		probs, err := json.Marshal(category.Probs)
		if err != nil {
			return store.PostTrackResult{}, fmt.Errorf("编码分类概率: %w", err)
		}
		images, err := s.ListTrackImages(ctx, id)
		if err != nil {
			return store.PostTrackResult{}, err
		}
		output := &stagedTrackImages{root: c.blobRoot}
		if err := c.segment(ctx, track.UUID, images, output); err != nil {
			output.cleanup()
			return store.PostTrackResult{}, err
		}
		return store.PostTrackResult{Status: next, Category: &category.Category, CategoryConfidence: &category.Confidence,
			CategoryProbs: probs, Cleanup: output.cleanup,
			Persist: func(ctx context.Context, tx *store.Store) error {
				return output.persist(ctx, tx, id)
			}}, nil
	}
}

// segment 按实际 protobuf 大小控制批次，留下回包可能大于请求的余量。
func (c *trackClassification) segment(ctx context.Context, uuid string, images []store.TrackImage, output *stagedTrackImages) error {
	var request pb.SegmentBodiesRequest
	var keys []store.TrackImage
	batchSize := 0
	flush := func() error {
		if len(keys) == 0 {
			return nil
		}
		reply, err := c.segmenter.SegmentBodies(ctx, &request)
		if err != nil {
			return fmt.Errorf("分割轨迹 %s: %w", uuid, err)
		}
		results := reply.GetResults()
		if len(results) != len(keys) {
			return fmt.Errorf("轨迹 %s 的分割回包数量不匹配", uuid)
		}
		for i, result := range results {
			image := result.GetImage()
			if image == nil {
				continue
			}
			source := request.Images[i]
			if image.Encoding != pb.Image_ENCODING_JPEG || !sameJPEGSize(image.Data, int(source.Width), int(source.Height)) {
				return fmt.Errorf("分割图 %s 不是与输入同尺寸的 JPEG", keys[i].ObjectKey)
			}
			if err := output.stage(keys[i], image.Data); err != nil {
				return err
			}
		}
		request.Images, keys, batchSize = nil, nil, 0
		return nil
	}
	for _, input := range images {
		if input.Kind != "body" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		key := store.TrackImage{Kind: "seg", Seq: input.Seq, ObjectKey: fmt.Sprintf("tracks/%s/seg/%05d.jpg", uuid, input.Seq)}
		data, err := os.ReadFile(filepath.Join(c.blobRoot, filepath.FromSlash(input.ObjectKey)))
		if err != nil {
			return fmt.Errorf("读取人体图 %s: %w", input.ObjectKey, err)
		}
		size, err := jpeg.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return fmt.Errorf("读取人体 JPEG %s: %w", input.ObjectKey, err)
		}
		reused, err := output.reuse(key, size.Width, size.Height)
		if err != nil {
			return err
		}
		if reused {
			continue
		}
		image := &pb.Image{Encoding: pb.Image_ENCODING_JPEG, Data: data, Width: int32(size.Width), Height: int32(size.Height)}
		// images 是字段 1，每张图包含字段标签和长度前缀。
		n := protowire.SizeTag(1) + protowire.SizeBytes(proto.Size(image))
		if n > c.maxBytes {
			return fmt.Errorf("人体图 %s 超过 gRPC 消息上限", input.ObjectKey)
		}
		if len(keys) == 16 || batchSize+n > c.maxBytes/2 {
			if err := flush(); err != nil {
				return err
			}
		}
		request.Images = append(request.Images, image)
		keys = append(keys, key)
		batchSize += n
	}
	return flush()
}

package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	pb "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/config"
	"github.com/Squid2333/invisiscan-ai/go/internal/store"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// configuredPostTrack 只在两个端点和本地库都已配置时注册分类及分割处理器。
func configuredPostTrack(cfg config.Config) (postTrackOptions, func(), error) {
	if cfg.DatabaseURL == "" || cfg.ClassificationTarget == "" || cfg.SegmentationTarget == "" {
		return postTrackOptions{}, func() {}, nil
	}
	classifier, err := NewPerceptionConnection(cfg.ClassificationTarget, cfg.MaxMessageBytes)
	if err != nil {
		return postTrackOptions{}, nil, fmt.Errorf("创建轨迹分类连接: %w", err)
	}
	segmenter, err := NewPerceptionConnection(cfg.SegmentationTarget, cfg.MaxMessageBytes)
	if err != nil {
		_ = classifier.Close()
		return postTrackOptions{}, nil, fmt.Errorf("创建人体分割连接: %w", err)
	}
	options := postTrackOptions{
		classifier: &trackClassification{
			classifier: pb.NewTrajectoryClassificationServiceClient(classifier),
			segmenter:  pb.NewBodySegmentationServiceClient(segmenter),
			blobRoot:   cfg.BlobRoot, maxBytes: cfg.MaxMessageBytes, timeout: cfg.PostTrackTimeout,
		},
		// RPC 完成后给稳定键发布和数据库提交保留时间。
		policy: postTrackPolicy{
			leaseFor: cfg.PostTrackTimeout + 10*time.Second, scanEvery: time.Second,
			retryBase: 2 * time.Second, retryMax: time.Minute, maxAttempts: 5,
		},
	}
	return options, func() {
		_ = segmenter.Close()
		_ = classifier.Close()
	}, nil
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
		output := &trackSegments{root: c.blobRoot}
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
func (c *trackClassification) segment(ctx context.Context, uuid string, images []store.TrackImage, output *trackSegments) error {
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

// trackSegments 先暂存推理结果，持有效租约时才把新图片发布到稳定键。
type trackSegments struct {
	root, temp string
	images     []store.TrackImage
	staged     []store.TrackImage
}

// sameJPEGSize 检查回包或本地复用文件的格式和尺寸。
func sameJPEGSize(data []byte, width, height int) bool {
	decoded, err := jpeg.Decode(bytes.NewReader(data))
	return err == nil && decoded.Bounds().Dx() == width && decoded.Bounds().Dy() == height
}

// reuse 进程可能在发布图片后、登记前退出，同尺寸的已发布图可以重新登记。
func (o *trackSegments) reuse(image store.TrackImage, width, height int) (bool, error) {
	data, err := os.ReadFile(filepath.Join(o.root, filepath.FromSlash(image.ObjectKey)))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("读取已发布的分割图 %s: %w", image.ObjectKey, err)
	}
	if !sameJPEGSize(data, width, height) {
		return false, fmt.Errorf("已发布的分割图 %s 无效或尺寸不符", image.ObjectKey)
	}
	o.images = append(o.images, image)
	return true, nil
}

// stage 一次请求只在内存中保留当前批次，已完成的 JPEG 暂存到相同文件系统。
func (o *trackSegments) stage(image store.TrackImage, data []byte) error {
	if o.temp == "" {
		dir, err := os.MkdirTemp(o.root, ".seg-")
		if err != nil {
			return fmt.Errorf("创建分割图暂存目录: %w", err)
		}
		o.temp = dir
	}
	file, err := os.OpenFile(filepath.Join(o.temp, filepath.Base(image.ObjectKey)), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("暂存分割图 %s: %w", image.ObjectKey, err)
	}
	_, writeErr := file.Write(data)
	err = errors.Join(writeErr, file.Sync(), file.Close())
	if err != nil {
		return fmt.Errorf("写入暂存分割图 %s: %w", image.ObjectKey, err)
	}
	o.images = append(o.images, image)
	o.staged = append(o.staged, image)
	return nil
}

// persist 原子发布完整文件后，使用阶段事务登记图像。
func (o *trackSegments) persist(ctx context.Context, tx *store.Store, id int64) error {
	for _, image := range o.staged {
		if err := ctx.Err(); err != nil {
			return err
		}
		target := filepath.Join(o.root, filepath.FromSlash(image.ObjectKey))
		if err := os.MkdirAll(filepath.Dir(target), 0750); err != nil {
			return fmt.Errorf("创建分割图目录: %w", err)
		}
		if err := os.Link(filepath.Join(o.temp, filepath.Base(target)), target); err != nil {
			return fmt.Errorf("发布分割图 %s: %w", image.ObjectKey, err)
		}
	}
	return tx.InsertTrackImages(ctx, id, o.images)
}

// cleanup 只清理本次任务创建的暂存目录，已发布的图片保留给重试。
func (o *trackSegments) cleanup() {
	if o.temp != "" {
		_ = os.RemoveAll(o.temp)
	}
}

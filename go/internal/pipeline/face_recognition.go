package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"image/jpeg"
	"os"
	"path/filepath"

	pb "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/blob"
	"github.com/Squid2333/invisiscan-ai/go/internal/store"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

type faceRecognition struct {
	objects                                     blob.S3
	alignment                                   pb.FaceAlignmentServiceClient
	embedding                                   pb.FaceEmbeddingServiceClient
	quality                                     pb.FaceQualityServiceClient
	blobRoot                                    string
	model                                       string
	maxBytes                                    int
	matchThreshold, enrollThreshold, minQuality float32
}

type trackFace struct {
	segment store.TrackImage
	aligned *pb.Image
}

type faceDecision struct {
	decision string
	rounds   int16
	score    float32
	matched  *store.RecognitionTemplate
	best     *pb.QualityResult
	feature  *pb.FaceEmbedding
}

// readFaceSegment 保留分割图的原始 JPEG 字节供两种对齐入口使用。
func (r *faceRecognition) readFaceSegment(input store.TrackImage) (*pb.Image, error) {
	data, err := os.ReadFile(filepath.Join(r.blobRoot, filepath.FromSlash(input.ObjectKey)))
	if err != nil {
		return nil, fmt.Errorf("读取分割图 %s: %w", input.ObjectKey, err)
	}
	size, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("读取分割 JPEG %s: %w", input.ObjectKey, err)
	}
	return &pb.Image{Encoding: pb.Image_ENCODING_JPEG, Data: data, Width: int32(size.Width), Height: int32(size.Height)}, nil
}

// faceBatchSizes 按字段 1 的实际线长切分请求，并给对齐图的回包体积留出余量。
func (r *faceRecognition) faceBatchSizes(n int, imageAt func(int) (*pb.Image, error), send func(int, []*pb.Image) error) error {
	var images []*pb.Image
	start, bytes := 0, 0
	maxImages := min(16, max(1, r.maxBytes/(64<<10)))
	for i := 0; i < n; i++ {
		image, err := imageAt(i)
		if err != nil {
			return err
		}
		size := protowire.SizeTag(1) + protowire.SizeBytes(proto.Size(image))
		if size > r.maxBytes {
			return fmt.Errorf("第 %d 张人脸请求超过 gRPC 消息上限", i)
		}
		if len(images) > 0 && (bytes+size > r.maxBytes || len(images) == maxImages) {
			if err := send(start, images); err != nil {
				return err
			}
			start, bytes, images = i, 0, nil
		}
		images = append(images, image)
		bytes += size
	}
	if len(images) != 0 {
		return send(start, images)
	}
	return nil
}

// alignTrack 逐批对齐，保留成功项与原始分割图的对应关系。
func (r *faceRecognition) alignTrack(ctx context.Context, trackUUID string, images []store.TrackImage, output *stagedTrackImages) ([]trackFace, error) {
	var segments []store.TrackImage
	for _, image := range images {
		if image.Kind == "seg" {
			segments = append(segments, image)
		}
	}
	var faces []trackFace
	err := r.faceBatchSizes(len(segments), func(i int) (*pb.Image, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return r.readFaceSegment(segments[i])
	}, func(start int, batch []*pb.Image) error {
		reply, err := r.alignment.AlignFaces(ctx, &pb.AlignFacesRequest{Images: batch})
		if err != nil {
			return fmt.Errorf("对齐轨迹人脸: %w", err)
		}
		if len(reply.GetFaces()) != len(batch) {
			return fmt.Errorf("人脸对齐回包数量不匹配")
		}
		for i, result := range reply.GetFaces() {
			segment := segments[start+i]
			key := store.TrackImage{Kind: "face", Seq: segment.Seq, ObjectKey: fmt.Sprintf("tracks/%s/face/%05d.jpg", trackUUID, segment.Seq)}
			data, err := output.reuseJPEG(key, 112, 112)
			if err != nil {
				return err
			}
			if data != nil {
				faces = append(faces, trackFace{segment: segment, aligned: &pb.Image{Encoding: pb.Image_ENCODING_JPEG, Data: data, Width: 112, Height: 112}})
				continue
			}
			if !result.GetFound() {
				continue
			}
			face := result.GetImage()
			if face.GetEncoding() != pb.Image_ENCODING_JPEG {
				return fmt.Errorf("对齐人脸没有返回 JPEG")
			}
			if err := output.stage(key, face.Data); err != nil {
				return err
			}
			faces = append(faces, trackFace{segment: segment, aligned: face})
		}
		return nil
	})
	return faces, err
}

// embedFaces 汇总可用特征，通过模型标识阻止不同模型的向量参与同一次打分。
func (r *faceRecognition) embedFaces(ctx context.Context, images []*pb.Image) ([]*pb.FaceEmbedding, error) {
	var features []*pb.FaceEmbedding
	err := r.faceBatchSizes(len(images), func(i int) (*pb.Image, error) { return images[i], nil }, func(_ int, batch []*pb.Image) error {
		reply, err := r.embedding.EmbedFaces(ctx, &pb.EmbedFacesRequest{Faces: batch})
		if err != nil {
			return fmt.Errorf("提取轨迹人脸特征: %w", err)
		}
		if reply.GetModel() != r.model {
			return fmt.Errorf("人脸特征模型不匹配，期望 %q，返回 %q", r.model, reply.GetModel())
		}
		if len(reply.GetEmbeddings()) != len(batch) {
			return fmt.Errorf("人脸特征回包数量不匹配")
		}
		for _, feature := range reply.GetEmbeddings() {
			if feature.GetOk() {
				features = append(features, feature)
			}
		}
		return nil
	})
	return features, err
}

// bestQuality 按旧分组步长抽样，再用原始分割图评估。同分时保留较早的帧序号。
func (r *faceRecognition) bestQuality(ctx context.Context, faces []trackFace) (*pb.QualityResult, error) {
	const maxSamples = 20
	step := max(1, len(faces)/maxSamples)
	var best *pb.QualityResult
	var bestSeq int32
	err := r.faceBatchSizes(min(len(faces), maxSamples), func(i int) (*pb.Image, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return r.readFaceSegment(faces[i*step].segment)
	}, func(start int, batch []*pb.Image) error {
		reply, err := r.quality.AssessQuality(ctx, &pb.AssessQualityRequest{Faces: batch})
		if err != nil {
			return fmt.Errorf("评估轨迹人脸质量: %w", err)
		}
		for _, candidate := range reply.GetResults() {
			idx := int(candidate.GetInputIndex())
			if idx < 0 || idx >= len(batch) {
				return fmt.Errorf("人脸质量回包索引超出批次范围: %d", idx)
			}
			seq := faces[(start+idx)*step].segment.Seq
			if best == nil || candidate.Quality > best.Quality || (candidate.Quality == best.Quality && seq < bestSeq) {
				best, bestSeq = candidate, seq
			}
		}
		return nil
	})
	return best, err
}

// decide 先做全轨迹比对，低分时用唯一的最高质量图再比一次。
func (r *faceRecognition) decide(ctx context.Context, faces []trackFace, templates []store.RecognitionTemplate) (faceDecision, error) {
	if len(faces) == 0 {
		return faceDecision{decision: "no_face", rounds: 1}, nil
	}
	images := make([]*pb.Image, len(faces))
	for i, face := range faces {
		images[i] = face.aligned
	}
	features, err := r.embedFaces(ctx, images)
	if err != nil {
		return faceDecision{}, err
	}
	vectors := make([][]float32, 0, len(features))
	for _, feature := range features {
		vectors = append(vectors, feature.Vector)
	}
	if match, score := bestFaceTemplate(vectors, templates); match != nil && score > r.matchThreshold {
		return faceDecision{decision: "matched", rounds: 1, score: score, matched: match}, nil
	}
	result := faceDecision{decision: "unmatched", rounds: 2}
	best, err := r.bestQuality(ctx, faces)
	if err != nil || best == nil {
		return result, err
	}
	features, err = r.embedFaces(ctx, []*pb.Image{best.GetRealigned()})
	if err != nil || len(features) == 0 {
		return result, err
	}
	match, score := bestFaceTemplate([][]float32{features[0].Vector}, templates)
	result.score = score
	if match != nil && score >= r.enrollThreshold {
		result.decision, result.matched = "matched", match
	} else if best.Quality >= r.minQuality {
		result.decision, result.best, result.feature = "enrolled", best, features[0]
	}
	return result, nil
}

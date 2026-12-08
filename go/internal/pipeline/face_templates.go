package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"log/slog"
	"time"

	pb "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/store/db"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/pgvector/pgvector-go"
	"google.golang.org/protobuf/proto"
)

// BlobStore 只向轮询进程提供按键读取原图的能力。
type BlobStore interface {
	Read(context.Context, string, int64) ([]byte, error)
}

// FaceTemplateWorker 在主机 A 为某一个模型补算模板特征。
type FaceTemplateWorker struct {
	Queries     *db.Queries
	Objects     BlobStore
	Alignment   pb.FaceAlignmentServiceClient
	Embedding   pb.FaceEmbeddingServiceClient
	Model       string
	MaxAttempts int32
	MaxBytes    int
	Timeout     time.Duration
}

// Run 启动时查一次，之后每五秒继续扫描，数据库暂时断开时保持轮询。
func (w FaceTemplateWorker) Run(ctx context.Context, logger *slog.Logger) {
	timer := time.NewTicker(5 * time.Second)
	defer timer.Stop()
	for ctx.Err() == nil {
		if err := w.Poll(ctx); err != nil && ctx.Err() == nil {
			logger.Error("轮询人脸模板失败", "model", w.Model, "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
}

// Poll 在事务外读取原图和调用模型。数据库按原状态和尝试次数更新，避免覆盖并行结果。
func (w FaceTemplateWorker) Poll(ctx context.Context) error {
	templates, err := w.Queries.PendingFaceTemplates(ctx, w.Model)
	if err != nil {
		return fmt.Errorf("查询待计算模板: %w", err)
	}
	for _, template := range templates {
		workCtx, cancel := context.WithTimeout(ctx, w.Timeout)
		embedding, err := w.compute(workCtx, template.ObjectKey)
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		row := db.SaveFaceEmbeddingParams{TemplateID: template.ID, ModelName: w.Model, Attempts: template.Attempts}
		if err == nil {
			row.Status = "ready"
			row.EmbeddingText = pgtype.Text{String: pgvector.NewVector(embedding.Vector).String(), Valid: true}
			row.Norm = pgtype.Float4{Float32: embedding.Norm, Valid: true}
		} else {
			row.Status = "pending"
			if template.Attempts+1 >= w.MaxAttempts {
				row.Status = "failed"
			}
			row.Error = pgtype.Text{String: err.Error(), Valid: true}
		}
		if err := w.Queries.SaveFaceEmbedding(ctx, row); err != nil {
			return fmt.Errorf("写入模板 %d 的特征: %w", template.ID, err)
		}
	}
	return nil
}

// compute 识别下载图片的真实编码，然后按底库约定完成对齐和提特征。
func (w FaceTemplateWorker) compute(ctx context.Context, key string) (*pb.FaceEmbedding, error) {
	data, err := w.Objects.Read(ctx, key, int64(w.MaxBytes))
	if err != nil {
		return nil, err
	}
	size, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("读取模板图片头: %w", err)
	}
	encoding := pb.Image_ENCODING_JPEG
	if format == "png" {
		encoding = pb.Image_ENCODING_PNG
	}
	request := &pb.AlignFacesRequest{Lossless: true, Images: []*pb.Image{{
		Data: data, Encoding: encoding, Width: int32(size.Width), Height: int32(size.Height),
	}}}
	if proto.Size(request) > w.MaxBytes {
		return nil, fmt.Errorf("模板对齐请求超过消息大小上限")
	}
	faces, err := w.Alignment.AlignFaces(ctx, request)
	if err != nil {
		return nil, fmt.Errorf("对齐模板人脸: %w", err)
	}
	if len(faces.Faces) != 1 || !faces.Faces[0].Found {
		return nil, fmt.Errorf("模板中未找到可对齐的人脸")
	}
	if faces.Faces[0].Image.GetEncoding() != pb.Image_ENCODING_PNG {
		return nil, fmt.Errorf("对齐服务未返回请求的无损 PNG")
	}
	features, err := w.Embedding.EmbedFaces(ctx, &pb.EmbedFacesRequest{Faces: []*pb.Image{faces.Faces[0].Image}})
	if err != nil {
		return nil, fmt.Errorf("提取模板特征: %w", err)
	}
	if features.Model != w.Model {
		return nil, fmt.Errorf("特征模型不匹配，期望 %q，返回 %q", w.Model, features.Model)
	}
	if len(features.Embeddings) != 1 || !features.Embeddings[0].Ok {
		return nil, fmt.Errorf("模板特征提取失败")
	}
	return features.Embeddings[0], nil
}

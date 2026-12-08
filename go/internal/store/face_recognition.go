package store

import (
	"context"
	"encoding/json"
	"fmt"

	db "github.com/Squid2333/invisiscan-ai/go/internal/store/db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/pgvector/pgvector-go"
)

// FaceRecognitionTrack 返回识别日志所需的归属和原始轨迹时间。
func (s *Store) FaceRecognitionTrack(ctx context.Context, id int64) (db.FaceRecognitionTrackRow, error) {
	row, err := s.queries.FaceRecognitionTrack(ctx, id)
	if err != nil {
		return row, fmt.Errorf("读取轨迹 %d 的识别元数据: %w", id, err)
	}
	return row, nil
}

// FaceEnrollment 对应已经写入模板桶的一份原图和从该图提取的特征。
type FaceEnrollment struct {
	SubjectUUID, TemplateUUID uuid.UUID
	ObjectKey, Model          string
	Quality, Norm             float32
	Vector                    []float32
}

// SaveFaceRecognition 由已锁定轨迹的阶段事务调用，登记与日志一起成功或回滚。
func (s *Store) SaveFaceRecognition(ctx context.Context, log RecognitionLog, trackUUID uuid.UUID, enrollment *FaceEnrollment) error {
	if enrollment != nil {
		if err := s.enrollFace(ctx, &log, *enrollment); err != nil {
			return err
		}
	}
	_, inserted, err := s.InsertRecognitionLog(ctx, log)
	if err != nil {
		return err
	}
	if !inserted {
		return fmt.Errorf("轨迹 %d 的识别日志已存在，回滚这次结果", log.TrackID)
	}
	// 消费端按事件 ID 向前读，写入方用同一个事务锁保持 ID 和提交顺序一致。
	if err := s.queries.LockDomainEventOrder(ctx); err != nil {
		return fmt.Errorf("锁定领域事件写入顺序: %w", err)
	}
	payload := map[string]any{"track_uuid": trackUUID, "recognition_uuid": log.UUID, "decision": log.Decision}
	if err := s.writeRecognitionEvent(ctx, "recognition.created", trackUUID, payload); err != nil {
		return err
	}
	if enrollment != nil {
		payload["subject_uuid"] = enrollment.SubjectUUID
		payload["template_uuid"] = enrollment.TemplateUUID
		return s.writeRecognitionEvent(ctx, "subject.auto_enrolled", enrollment.SubjectUUID, payload)
	}
	return nil
}

// enrollFace 保持 A 侧对主体和模板只插入，向量按当前模型写入 ready 记录。
func (s *Store) enrollFace(ctx context.Context, log *RecognitionLog, face FaceEnrollment) error {
	subject, err := s.queries.EnrollFaceSubject(ctx, pgtype.UUID{Bytes: face.SubjectUUID, Valid: true})
	if err != nil {
		return fmt.Errorf("登记陌生人: %w", err)
	}
	template, err := s.queries.EnrollFaceTemplate(ctx, db.EnrollFaceTemplateParams{
		Uuid: pgtype.UUID{Bytes: face.TemplateUUID, Valid: true}, SubjectID: subject, ObjectKey: face.ObjectKey,
		Quality: pgtype.Float4{Float32: face.Quality, Valid: true}, SourceTrackID: pgtype.Int8{Int64: log.TrackID, Valid: true},
	})
	if err != nil {
		return fmt.Errorf("登记陌生人模板: %w", err)
	}
	if err := s.queries.InsertEnrolledFaceEmbedding(ctx, db.InsertEnrolledFaceEmbeddingParams{
		TemplateID: template, ModelName: face.Model, VectorText: pgvector.NewVector(face.Vector).String(),
		Norm: pgtype.Float4{Float32: face.Norm, Valid: true},
	}); err != nil {
		return fmt.Errorf("登记陌生人特征: %w", err)
	}
	log.SubjectID, log.MatchedTemplateID = &subject, &template
	return nil
}

// writeRecognitionEvent 使用外部可读取的 UUID 关联轨迹和人脸识别结果。
func (s *Store) writeRecognitionEvent(ctx context.Context, eventType string, aggregate uuid.UUID, payload map[string]any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("编码领域事件 %q: %w", eventType, err)
	}
	if err := s.queries.InsertDomainEvent(ctx, db.InsertDomainEventParams{
		Type: eventType, AggregateUuid: pgtype.UUID{Bytes: aggregate, Valid: true}, Payload: data,
	}); err != nil {
		return fmt.Errorf("写入领域事件 %q: %w", eventType, err)
	}
	return nil
}

type RecognitionTemplate struct {
	ID, SubjectID int64
	Vector        []float32
}

// RecognitionFaceTemplates 每条轨迹重新查库，两轮复用本次读出的模板。
func (s *Store) RecognitionFaceTemplates(ctx context.Context, model string) ([]RecognitionTemplate, error) {
	rows, err := s.queries.RecognitionFaceTemplates(ctx, model)
	if err != nil {
		return nil, fmt.Errorf("读取模型 %q 的识别模板: %w", model, err)
	}
	templates := make([]RecognitionTemplate, 0, len(rows))
	for _, row := range rows {
		var vector pgvector.Vector
		if err := vector.Scan(row.VectorText); err != nil {
			return nil, fmt.Errorf("读取模板 %d 的特征: %w", row.TemplateID, err)
		}
		templates = append(templates, RecognitionTemplate{ID: row.TemplateID, SubjectID: row.SubjectID, Vector: vector.Slice()})
	}
	return templates, nil
}

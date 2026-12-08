package pipeline

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	pb "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/blob"
	"github.com/Squid2333/invisiscan-ai/go/internal/config"
	"github.com/Squid2333/invisiscan-ai/go/internal/store"
	"github.com/google/uuid"
	"google.golang.org/grpc"
)

// configuredFaceRecognition 建立三个独立服务的连接，并复用 A 的模板桶配置。
func configuredFaceRecognition(ctx context.Context, cfg config.Config) (*faceRecognition, func(), error) {
	startup, cancel := context.WithTimeout(ctx, cfg.StartupTimeout)
	defer cancel()
	objects, err := blob.OpenS3(startup, cfg.FaceTemplateBucket, cfg.FaceS3Endpoint, cfg.FaceS3PathStyle)
	if err != nil {
		return nil, nil, err
	}
	connections := make([]*grpc.ClientConn, 0, 3)
	closeAll := func() {
		for _, conn := range connections {
			_ = conn.Close()
		}
	}
	for _, target := range []string{cfg.FaceAlignmentTarget, cfg.FaceEmbeddingTarget, cfg.FaceQualityTarget} {
		conn, err := NewPerceptionConnection(target, cfg.MaxMessageBytes)
		if err != nil {
			closeAll()
			return nil, nil, fmt.Errorf("创建人脸识别 RPC 连接 %q: %w", target, err)
		}
		connections = append(connections, conn)
	}
	return &faceRecognition{
		alignment: pb.NewFaceAlignmentServiceClient(connections[0]), embedding: pb.NewFaceEmbeddingServiceClient(connections[1]),
		quality: pb.NewFaceQualityServiceClient(connections[2]), objects: objects,
		blobRoot: cfg.BlobRoot, model: cfg.FaceModel, maxBytes: cfg.MaxMessageBytes,
		matchThreshold: cfg.MatchThreshold, enrollThreshold: cfg.EnrollThreshold, minQuality: cfg.EnrollMinQuality,
	}, closeAll, nil
}

// handler 将推理和模板上传留在事务外，交给后处理 worker 复核租约后提交。
func (r *faceRecognition) handler(s *store.Store) postTrackHandler {
	return func(ctx context.Context, lease store.PostTrackLease) (result store.PostTrackResult, err error) {
		id := lease.TrackID
		if _, err := s.GetRecognitionLog(ctx, id, "face"); err == nil {
			return store.PostTrackResult{Status: "identified"}, nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return store.PostTrackResult{}, err
		}
		track, err := s.FaceRecognitionTrack(ctx, id)
		if err != nil {
			return store.PostTrackResult{}, err
		}
		images, err := s.ListTrackImages(ctx, id)
		if err != nil {
			return store.PostTrackResult{}, err
		}
		output := &stagedTrackImages{root: r.blobRoot}
		defer func() {
			if err != nil {
				output.cleanup()
			}
		}()
		trackUUID := uuid.UUID(track.Uuid.Bytes)
		faces, err := r.alignTrack(ctx, trackUUID.String(), images, output)
		if err != nil {
			return store.PostTrackResult{}, err
		}
		var templates []store.RecognitionTemplate
		if len(faces) > 0 {
			templates, err = s.RecognitionFaceTemplates(ctx, r.model)
			if err != nil {
				return store.PostTrackResult{}, err
			}
		}
		decision, err := r.decide(ctx, faces, templates)
		if err != nil {
			return store.PostTrackResult{}, err
		}
		log := store.RecognitionLog{UUID: uuid.NewString(), TrackID: id, EventID: track.EventID, CameraID: track.CameraID,
			LocationID: track.LocationID, OccurredAt: track.StartedAt.Time, Modality: "face", Action: "enter",
			Score: decision.score, Rounds: decision.rounds, Decision: decision.decision}
		if decision.matched != nil {
			log.SubjectID, log.MatchedTemplateID = &decision.matched.SubjectID, &decision.matched.ID
		}
		var enrollment *store.FaceEnrollment
		if decision.decision == "enrolled" {
			enrollment, err = r.prepareEnrollment(ctx, trackUUID, decision)
			if err != nil {
				return store.PostTrackResult{}, err
			}
		}
		return store.PostTrackResult{Status: "identified", Cleanup: output.cleanup,
			Persist: func(ctx context.Context, tx *store.Store) error {
				if err := output.persist(ctx, tx, id); err != nil {
					return err
				}
				return tx.SaveFaceRecognition(ctx, log, trackUUID, enrollment)
			}}, nil
	}
}

// prepareEnrollment 为相同轨迹和相同 JPEG 派生稳定对象键，复跑时沿用原图。
func (r *faceRecognition) prepareEnrollment(ctx context.Context, track uuid.UUID, decision faceDecision) (*store.FaceEnrollment, error) {
	image := decision.best.GetRealigned()
	if image.GetEncoding() != pb.Image_ENCODING_JPEG || !sameJPEGSize(image.GetData(), 112, 112) {
		return nil, fmt.Errorf("自动登记需要 112×112 的 JPEG")
	}
	subject := uuid.NewSHA1(track, []byte("face-enrollment-subject"))
	digest := sha256.Sum256(image.Data)
	template := uuid.NewSHA1(subject, digest[:])
	key := fmt.Sprintf("subjects/%s/%s.jpg", subject, template)
	if err := r.objects.PutJPEGOnce(ctx, key, image.Data); err != nil {
		return nil, err
	}
	return &store.FaceEnrollment{SubjectUUID: subject, TemplateUUID: template, ObjectKey: key, Model: r.model,
		Quality: decision.best.Quality, Norm: decision.feature.Norm, Vector: decision.feature.Vector}, nil
}

package pipeline

import (
	"testing"

	pb "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/store"
	"github.com/pgvector/pgvector-go"
)

func TestPostTrackReplayRecognitionBranches(t *testing.T) {
	ctx, _, pool := postTrackPostgres(t)
	s := store.New(pool)
	camera := recoveryCamera(t, ctx, pool, "replay-branches")
	root := t.TempDir()
	photo := testFaceJPEG(t, 112)
	one, two := make([]float32, 512), make([]float32, 512)
	one[0], two[1] = 1, 1
	var oldSubject, newSubject int64
	for _, id := range []*int64{&oldSubject, &newSubject} {
		if err := pool.QueryRow(ctx, "INSERT INTO subjects(uuid,kind) VALUES(gen_random_uuid(),'unknown') RETURNING id").Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	var templates []int64
	for _, v := range [][]float32{one, two} {
		var id int64
		if err := pool.QueryRow(ctx, `INSERT INTO face_templates(uuid,subject_id,object_key,source)
			VALUES(gen_random_uuid(),$1,gen_random_uuid()::text,'manual') RETURNING id`, oldSubject).Scan(&id); err != nil {
			t.Fatal(err)
		}
		templates = append(templates, id)
		postTrackExec(t, ctx, pool, `INSERT INTO face_embeddings(template_id,model_name,status,embedding)
			VALUES($1,'replay','ready',$2::text::vector)`, id, pgvector.NewVector(v).String())
	}
	noFace, firstFail := false, false
	var quality *pb.QualityResult
	r := &faceRecognition{blobRoot: root, maxBytes: 1 << 20, model: "replay", matchThreshold: .35, enrollThreshold: .349, minQuality: .15,
		alignment: alignFacesCall(func(req *pb.AlignFacesRequest) (*pb.AlignFacesResponse, error) {
			reply := &pb.AlignFacesResponse{}
			for range req.Images {
				reply.Faces = append(reply.Faces, &pb.AlignedFace{Found: !noFace, Image: photo})
			}
			return reply, nil
		}), embedding: embedFacesCall(func(req *pb.EmbedFacesRequest) (*pb.EmbedFacesResponse, error) {
			reply := &pb.EmbedFacesResponse{Model: "replay"}
			for i := range req.Faces {
				reply.Embeddings = append(reply.Embeddings, &pb.FaceEmbedding{Ok: i == 0 && !firstFail, Vector: one, Norm: 1})
			}
			return reply, nil
		}), quality: assessQualityCall(func(*pb.AssessQualityRequest) (*pb.AssessQualityResponse, error) {
			reply := &pb.AssessQualityResponse{}
			if quality != nil {
				reply.Results = []*pb.QualityResult{quality}
			}
			return reply, nil
		})}
	worker := newPostTrackWorker(s, camera, "replay-branches", postTrackOptions{recognition: r, policy: testPostTrackPolicy()})
	check := func(t *testing.T, decision string, rounds int16, subject int64, count int) {
		t.Helper()
		candidates, err := s.RecognitionFaceTemplates(ctx, "replay")
		if err != nil || len(candidates) != count {
			t.Fatalf("参与识别的模板数 %d，期望 %d，%v", len(candidates), count, err)
		}
		if count == 2 && (candidates[0].ID != templates[0] || candidates[1].ID != templates[1] || candidates[0].SubjectID != candidates[1].SubjectID) {
			t.Fatalf("模板集合或归属不符: %+v", candidates)
		}
		id := seedClassifiedFaceTrack(t, ctx, pool, camera, root, photo.Data, photo.Data)
		if err := worker.drain(ctx, worker.stages()); err != nil {
			t.Fatal(err)
		}
		requireTrackStatus(t, ctx, pool, id, "identified")
		log, err := s.GetRecognitionLog(ctx, id, "face")
		if err != nil || log.Decision != decision || log.Rounds != rounds {
			t.Fatalf("落库结果 %+v, %v", log, err)
		}
		if decision == "matched" {
			if log.SubjectID == nil || *log.SubjectID != subject || log.MatchedTemplateID == nil || *log.MatchedTemplateID != templates[0] || log.Score != 1 {
				t.Fatalf("部分特征成功或模板归属结果不符: %+v", log)
			}
		} else if log.SubjectID != nil || log.MatchedTemplateID != nil || log.Score != 0 {
			t.Fatalf("未命中记录不符: %+v", log)
		}
	}
	t.Run("部分特征成功且同人有两张模板", func(t *testing.T) { check(t, "matched", 1, oldSubject, 2) })
	t.Run("全部特征失败", func(t *testing.T) {
		firstFail = true
		check(t, "unmatched", 2, 0, 2)
		firstFail = false
	})
	t.Run("无人脸", func(t *testing.T) {
		noFace = true
		check(t, "no_face", 1, 0, 2)
		noFace = false
	})
	t.Run("合并后命中新身份", func(t *testing.T) {
		postTrackExec(t, ctx, pool, "UPDATE face_templates SET subject_id=$1 WHERE subject_id=$2", newSubject, oldSubject)
		postTrackExec(t, ctx, pool, "UPDATE subjects SET merged_into=$1 WHERE id=$2", newSubject, oldSubject)
		check(t, "matched", 1, newSubject, 2)
	})
	t.Run("停用后低质量陌生人", func(t *testing.T) {
		postTrackExec(t, ctx, pool, "UPDATE subjects SET active=false WHERE id=$1", newSubject)
		quality = &pb.QualityResult{Quality: .1499, Realigned: photo}
		check(t, "unmatched", 2, 0, 0)
	})
}

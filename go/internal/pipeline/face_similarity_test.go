package pipeline

import (
	"math"
	"testing"

	"github.com/Squid2333/invisiscan-ai/go/internal/store"
	"github.com/pgvector/pgvector-go"
)

func TestBestFaceTemplate(t *testing.T) {
	q := [][]float32{{1, 0}, {0, 1}}
	templates := []store.RecognitionTemplate{
		{ID: 3, SubjectID: 2, Vector: []float32{0, 1}}, {ID: 2, SubjectID: 1, Vector: []float32{1, 0}},
		{ID: 1, SubjectID: 1, Vector: []float32{-1, 0}},
	}
	if got, score := bestFaceTemplate(q, templates); got.ID != 2 || score != .5 {
		t.Fatalf("同分未按模板 ID 决定: %+v, %v", got, score)
	}
	if got, score := bestFaceTemplate(q, templates[2:]); got.ID != 1 || score != -.5 {
		t.Fatalf("仅有负分候选: %+v, %v", got, score)
	}
	for _, test := range []struct {
		queries   [][]float32
		templates []store.RecognitionTemplate
	}{
		{nil, templates}, {q, nil},
	} {
		if got, score := bestFaceTemplate(test.queries, test.templates); got != nil || score != 0 {
			t.Fatalf("空输入: %+v, %v", got, score)
		}
	}
}

func TestFaceRecognitionTemplatesPostgres(t *testing.T) {
	ctx, _, pool := postTrackPostgres(t)
	s := store.New(pool)
	camera := recoveryCamera(t, ctx, pool, "face-template-query")
	trackID := postTrackEnded(t, ctx, pool, camera)
	track, err := s.FaceRecognitionTrack(ctx, trackID)
	if err != nil || track.ID != trackID || track.CameraID != camera || track.EventID == 0 || !track.StartedAt.Valid || track.LocationID == 0 {
		t.Fatalf("轨迹元数据: %+v %v", track, err)
	}
	var subject, target int64
	for _, id := range []*int64{&subject, &target} {
		if err := pool.QueryRow(ctx, `INSERT INTO subjects(uuid,kind) VALUES(gen_random_uuid(),'unknown') RETURNING id`).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	create := func(owner int64, active, deleted bool, model, status string, first float32) int64 {
		t.Helper()
		var id int64
		if err := pool.QueryRow(ctx, `INSERT INTO face_templates(uuid,subject_id,object_key,source,active,deleted_at)
			VALUES(gen_random_uuid(),$1,gen_random_uuid()::text,'manual',$2,CASE WHEN $3::bool THEN now() END) RETURNING id`, owner, active, deleted).Scan(&id); err != nil {
			t.Fatal(err)
		}
		var data any
		if status == "ready" {
			vector := make([]float32, 512)
			vector[0] = first
			data = pgvector.NewVector(vector).String()
		}
		postTrackExec(t, ctx, pool, `INSERT INTO face_embeddings(template_id,model_name,status,embedding) VALUES($1,$2,$3,$4::text::vector)`, id, model, status, data)
		return id
	}
	first := create(subject, true, false, "wanted", "ready", 1)
	second := create(target, true, false, "wanted", "ready", -1)
	create(subject, false, false, "wanted", "ready", 1)
	create(subject, true, true, "wanted", "ready", 1)
	create(subject, true, false, "other", "ready", 1)
	create(subject, true, false, "wanted", "pending", 1)
	rows, err := s.RecognitionFaceTemplates(ctx, "wanted")
	if err != nil || len(rows) != 2 || rows[0].ID != first || rows[1].ID != second {
		t.Fatalf("模型和状态过滤: %+v %v", rows, err)
	}
	q := make([]float32, 512)
	q[0] = -1
	match, score := bestFaceTemplate([][]float32{q}, rows)
	var dbID int64
	var dbScore float64
	if err := pool.QueryRow(ctx, `SELECT template_id, -(embedding <#> $1::text::vector) FROM face_embeddings
		WHERE template_id IN ($2,$3) ORDER BY embedding <#> $1::text::vector LIMIT 1`, pgvector.NewVector(q).String(), first, second).
		Scan(&dbID, &dbScore); err != nil || match.ID != dbID || math.Abs(float64(score)-dbScore) > 1e-6 {
		t.Fatalf("Go / pgvector 分数: %v/%v 模板: %v/%v 错误: %v", score, dbScore, match.ID, dbID, err)
	}
	for _, update := range []string{"SET active=false", "SET active=true, deleted_at=now()", "SET deleted_at=NULL, merged_into=$2"} {
		args := []any{subject}
		if update == "SET deleted_at=NULL, merged_into=$2" {
			args = append(args, target)
		}
		postTrackExec(t, ctx, pool, "UPDATE subjects "+update+" WHERE id=$1", args...)
		rows, err = s.RecognitionFaceTemplates(ctx, "wanted")
		if err != nil || len(rows) != 1 || rows[0].ID != second {
			t.Fatalf("下次识别读取更新 %s: %+v %v", update, rows, err)
		}
	}
}

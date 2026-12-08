package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pb "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/blob"
	"github.com/Squid2333/invisiscan-ai/go/internal/store/db"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/grpc"
)

type faceAlignStub struct{}

func (faceAlignStub) AlignFaces(_ context.Context, req *pb.AlignFacesRequest, _ ...grpc.CallOption) (*pb.AlignFacesResponse, error) {
	if !req.Lossless {
		return nil, fmt.Errorf("底库计算必须请求无损图")
	}
	return &pb.AlignFacesResponse{Faces: []*pb.AlignedFace{{Found: true, Image: &pb.Image{Encoding: pb.Image_ENCODING_PNG}}}}, nil
}

type faceEmbedStub string

func (s faceEmbedStub) EmbedFaces(context.Context, *pb.EmbedFacesRequest, ...grpc.CallOption) (*pb.EmbedFacesResponse, error) {
	vector := make([]float32, 512)
	vector[0] = 1
	return &pb.EmbedFacesResponse{Model: string(s), Embeddings: []*pb.FaceEmbedding{{Ok: true, Vector: vector, Norm: 2}}}, nil
}

func TestFaceTemplatesPostgres(t *testing.T) {
	ctx, _, pool := postTrackPostgres(t)
	var source bytes.Buffer
	if err := jpeg.Encode(&source, image.NewGray(image.Rect(0, 0, 112, 112)), nil); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/faces/subjects/missing.jpg" {
			http.Error(w, "missing", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(source.Bytes())
	}))
	t.Cleanup(server.Close)
	objects := blob.S3{Bucket: "faces", Client: s3.New(s3.Options{
		Region: "test-region", BaseEndpoint: aws.String(server.URL), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("integration", "integration", ""),
	})}
	worker := FaceTemplateWorker{Queries: db.New(pool), Objects: objects, Alignment: faceAlignStub{}, Embedding: faceEmbedStub("old"),
		Model: "old", MaxAttempts: 2, Timeout: 3 * time.Second, MaxBytes: 16 << 20}
	var subject int64
	if err := pool.QueryRow(ctx, `INSERT INTO subjects (uuid, name, kind) VALUES (gen_random_uuid(), 'test', 'known') RETURNING id`).Scan(&subject); err != nil {
		t.Fatal(err)
	}
	template := func(name string, active, deleted bool) int64 {
		t.Helper()
		var id int64
		err := pool.QueryRow(ctx, `INSERT INTO face_templates (uuid, subject_id, object_key, source, active, deleted_at)
		VALUES (gen_random_uuid(), $1, $2, 'manual', $3, CASE WHEN $4::boolean THEN now() END) RETURNING id`,
			subject, fmt.Sprintf("subjects/%s.jpg", name), active, deleted).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	good := template("good", true, false)
	missing := template("missing", true, false)
	_ = template("disabled", false, false)
	_ = template("deleted", true, true)
	poll := func() {
		t.Helper()
		if err := worker.Poll(ctx); err != nil {
			t.Fatal(err)
		}
	}
	check := func(id int64, model, status string, count int32, reason string) {
		t.Helper()
		var gotStatus, gotReason string
		var attempts int32
		var norm pgtype.Float4
		var dims pgtype.Int4
		err := pool.QueryRow(ctx, `SELECT status, attempts, coalesce(error, ''), norm, vector_dims(embedding)
			FROM face_embeddings WHERE template_id=$1 AND model_name=$2`, id, model).Scan(&gotStatus, &attempts, &gotReason, &norm, &dims)
		if err != nil || gotStatus != status || attempts != count || !strings.Contains(gotReason, reason) ||
			(status == "ready" && (norm.Float32 != 2 || dims.Int32 != 512)) {
			t.Fatalf("模板 %d/%s 状态 %s，尝试 %d，错误 %s，模长 %v，维度 %v：%v", id, model, gotStatus, attempts, gotReason, norm, dims, err)
		}
	}
	poll()
	check(good, "old", "ready", 0, "")
	check(missing, "old", "pending", 1, "404")
	poll()
	check(missing, "old", "failed", 2, "404")
	poll()
	check(missing, "old", "failed", 2, "404")
	worker.Model = "new"
	poll()
	check(good, "new", "pending", 1, "模型不匹配")
	worker.Embedding = faceEmbedStub("new")
	poll()
	check(good, "old", "ready", 0, "")
	check(good, "new", "ready", 1, "")
	newTemplate := template("newly-added", true, false)
	poll()
	check(newTemplate, "new", "ready", 0, "")
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM face_embeddings`).Scan(&count); err != nil || count != 5 {
		t.Fatalf("只为启用且未删除的模板入库，实际共 %d 行：%v", count, err)
	}
}

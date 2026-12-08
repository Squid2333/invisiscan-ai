package pipeline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	pb "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/blob"
	"github.com/Squid2333/invisiscan-ai/go/internal/config"
	"github.com/Squid2333/invisiscan-ai/go/internal/store"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"
)

type faceTestBucket struct {
	mu     sync.Mutex
	files  map[string][]byte
	puts   int
	server *httptest.Server
}

func newFaceTestBucket(t *testing.T) (*faceTestBucket, blob.S3) {
	t.Helper()
	b := &faceTestBucket{files: make(map[string][]byte)}
	b.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		defer b.mu.Unlock()
		if r.Method == http.MethodGet {
			if data, ok := b.files[r.URL.Path]; ok {
				_, _ = w.Write(data)
				return
			}
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPut || r.Header.Get("If-None-Match") != "*" || r.Header.Get("Content-Type") != "image/jpeg" {
			http.Error(w, "预期条件 JPEG 写入", http.StatusBadRequest)
			return
		}
		b.puts++
		if _, ok := b.files[r.URL.Path]; ok {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "读取对象失败", http.StatusBadRequest)
			return
		}
		b.files[r.URL.Path] = data
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(b.server.Close)
	client := s3.New(s3.Options{Region: "test-region", BaseEndpoint: aws.String(b.server.URL), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("integration", "integration", "")})
	return b, blob.S3{Client: client, Bucket: "faces"}
}

func TestFaceEnrollmentObjectRetry(t *testing.T) {
	b, objects := newFaceTestBucket(t)
	ctx := context.Background()
	r := faceRecognition{model: "first", objects: objects}
	photo := testFaceJPEG(t, 112)
	decision := faceDecision{best: &pb.QualityResult{Quality: .8, Realigned: photo}, feature: &pb.FaceEmbedding{Norm: 2, Vector: []float32{1}}}
	track := uuid.New()
	first, err := r.prepareEnrollment(ctx, track, decision)
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.prepareEnrollment(ctx, track, decision)
	if err != nil || first.ObjectKey != second.ObjectKey || first.SubjectUUID != second.SubjectUUID {
		t.Fatalf("重试对象键不一致: %+v，%v", second, err)
	}
	data, err := objects.Read(ctx, first.ObjectKey, int64(len(photo.Data)))
	if err != nil || !bytes.Equal(data, photo.Data) {
		t.Fatalf("原图未保留: %v", err)
	}
	if err := objects.PutJPEGOnce(ctx, first.ObjectKey, append([]byte(nil), photo.Data[:len(photo.Data)-1]...)); err == nil {
		t.Fatal("已存在对象须拒绝覆盖")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.files) != 1 || b.puts != 3 {
		t.Fatalf("对象数 %d，尝试数 %d", len(b.files), b.puts)
	}
}

func seedClassifiedFaceTrack(t *testing.T, ctx context.Context, pool *pgxpool.Pool, camera int64, root string, photos ...[]byte) int64 {
	t.Helper()
	s := store.New(pool)
	id := postTrackEnded(t, ctx, pool, camera)
	track, err := s.GetTrack(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for i, data := range photos {
		path := fmt.Sprintf("tracks/%s/seg/%05d.jpg", track.UUID, i)
		file := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(file), 0750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
		if err := s.InsertTrackImages(ctx, id, []store.TrackImage{{Kind: "seg", Seq: int32(i), ObjectKey: path}}); err != nil {
			t.Fatal(err)
		}
	}
	postTrackExec(t, ctx, pool, "UPDATE tracks SET status='classified', category='indoor' WHERE id=$1", id)
	return id
}

func TestFaceRecognitionWorkerPostgres(t *testing.T) {
	ctx, dsn, pool := postTrackPostgres(t)
	s := store.New(pool)
	camera := recoveryCamera(t, ctx, pool, "face-worker")
	root := t.TempDir()
	b, objects := newFaceTestBucket(t)
	photo := testFaceJPEG(t, 112)
	vector := make([]float32, 512)
	vector[0] = 1
	t.Setenv("AWS_REGION", "test-region")
	cfg := config.Config{DatabaseURL: dsn, StartupTimeout: time.Second, PostTrackTimeout: time.Second, MaxMessageBytes: 16 << 20, BlobRoot: root,
		FaceAlignmentTarget: "127.0.0.1:1", FaceEmbeddingTarget: "127.0.0.1:2", FaceQualityTarget: "127.0.0.1:3",
		FaceTemplateBucket: "faces", FaceS3Endpoint: b.server.URL, FaceS3PathStyle: true, FaceModel: "test", MatchThreshold: .35, EnrollThreshold: .349, EnrollMinQuality: .15}
	options, closeServices, err := configuredPostTrack(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	closeServices()
	if newPostTrackWorker(s, camera, "worker", options).stages().Indoor {
		t.Fatal("关闭识别时仍可领取室内轨迹")
	}
	cfg.FaceRecognitionEnabled = true
	options, closeServices, err = configuredPostTrack(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer closeServices()
	r := options.recognition
	r.objects = objects
	r.alignment = alignFacesCall(func(req *pb.AlignFacesRequest) (*pb.AlignFacesResponse, error) {
		return &pb.AlignFacesResponse{Faces: []*pb.AlignedFace{{Found: true, Image: photo}}}, nil
	})
	score := float32(.8)
	var modelOverride string
	r.embedding = embedFacesCall(func(*pb.EmbedFacesRequest) (*pb.EmbedFacesResponse, error) {
		model := r.model
		if modelOverride != "" {
			model = modelOverride
		}
		return &pb.EmbedFacesResponse{Model: model, Embeddings: []*pb.FaceEmbedding{{Ok: true, Vector: vector, Norm: 3}}}, nil
	})
	r.quality = assessQualityCall(func(*pb.AssessQualityRequest) (*pb.AssessQualityResponse, error) {
		return &pb.AssessQualityResponse{Results: []*pb.QualityResult{{Quality: score, Realigned: photo}}}, nil
	})
	worker := newPostTrackWorker(s, camera, "face-worker", options)
	if worker.stages() != (store.PostTrackStages{Indoor: true}) {
		t.Fatalf("启用范围：%+v", worker.stages())
	}
	claim := func(id int64) store.PostTrackLease {
		t.Helper()
		lease := requirePostTrackClaim(t, ctx, s, camera, worker.stages(), "face-worker")
		if lease.TrackID != id {
			t.Fatalf("认领错轨迹 %d，期望 %d", lease.TrackID, id)
		}
		return lease
	}
	apply := func(id int64) {
		t.Helper()
		if err := worker.handleClaim(ctx, claim(id), time.Now().Add(time.Second*3)); err != nil {
			t.Fatal(err)
		}
	}
	verify := func(id int64, decision string, rounds int16) store.RecognitionLog {
		t.Helper()
		requireTrackStatus(t, ctx, pool, id, "identified")
		log, err := s.GetRecognitionLog(ctx, id, "face")
		track, trackErr := s.FaceRecognitionTrack(ctx, id)
		if err != nil || trackErr != nil || log.Decision != decision || log.Rounds != rounds || log.Action != "enter" || !log.OccurredAt.Equal(track.StartedAt.Time) ||
			log.EventID != track.EventID || log.CameraID != camera || log.LocationID != track.LocationID {
			t.Fatalf("日志 %+v，轨迹 %+v，%v/%v", log, track, err, trackErr)
		}
		return log
	}
	outdoor := postTrackEnded(t, ctx, pool, camera)
	postTrackExec(t, ctx, pool, "UPDATE tracks SET status='pending_reid', category='outdoor' WHERE id=$1", outdoor)
	if _, err := s.ClaimPostTrack(ctx, camera, worker.stages(), "face-worker", time.Minute); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("识别 worker 领到了室外轨迹: %v", err)
	}

	enroll := seedClassifiedFaceTrack(t, ctx, pool, camera, root, photo.Data)
	lease := claim(enroll)
	result, err := worker.options.handlers["classified"](ctx, lease)
	if err != nil {
		t.Fatal(err)
	}
	postTrackExec(t, ctx, pool, "UPDATE tracks SET locked_until=now()-interval '1 second' WHERE id=$1", enroll)
	if err := s.CompletePostTrack(ctx, lease, result); !errors.Is(err, store.ErrPostTrackLeaseLost) {
		t.Fatalf("过期租约提交: %v", err)
	}
	result.Cleanup()
	if _, err := s.GetRecognitionLog(ctx, enroll, "face"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("过期租约写了日志: %v", err)
	}
	lease = claim(enroll)
	result, err = worker.options.handlers["classified"](ctx, lease)
	if err != nil {
		t.Fatal(err)
	}
	persist := result.Persist
	interrupted := errors.New("模拟识别结果写入后、事务提交前中断")
	result.Persist = func(ctx context.Context, tx *store.Store) error {
		if err := persist(ctx, tx); err != nil {
			return err
		}
		return interrupted
	}
	if err := s.CompletePostTrack(ctx, lease, result); !errors.Is(err, interrupted) {
		t.Fatalf("事务未进入预期的回滚点: %v", err)
	}
	result.Cleanup()
	var partialRows int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM subjects) + (SELECT count(*) FROM face_templates)
		+ (SELECT count(*) FROM face_embeddings) + (SELECT count(*) FROM recognition_logs)
		+ (SELECT count(*) FROM domain_events) + (SELECT count(*) FROM track_images WHERE kind='face')`).Scan(&partialRows); err != nil || partialRows != 0 {
		t.Fatalf("中断后存在部分提交的记录: %d, %v", partialRows, err)
	}
	postTrackExec(t, ctx, pool, "UPDATE tracks SET locked_until=now()-interval '1 second' WHERE id=$1", enroll)
	apply(enroll)
	log := verify(enroll, "enrolled", 2)
	if log.SubjectID == nil || log.MatchedTemplateID == nil || log.Score != 0 {
		t.Fatalf("登记日志: %+v", log)
	}
	var key, status, model string
	var norm float32
	if err := pool.QueryRow(ctx, `SELECT ft.object_key, fe.status, fe.model_name, fe.norm FROM face_templates ft JOIN face_embeddings fe ON fe.template_id=ft.id
		WHERE ft.id=$1 AND ft.subject_id=$2 AND ft.source_track_id=$3 AND ft.source='auto_enroll'`, *log.MatchedTemplateID, *log.SubjectID, enroll).Scan(&key, &status, &model, &norm); err != nil || status != "ready" || model != r.model || norm != 3 {
		t.Fatalf("登记模板: %q %q %q %f，%v", key, status, model, norm, err)
	}
	if data, err := objects.Read(ctx, key, 1<<20); err != nil || !bytes.Equal(data, photo.Data) {
		t.Fatalf("登记对象字节不符: %v", err)
	}
	b.mu.Lock()
	puts := b.puts
	b.mu.Unlock()
	if puts != 3 {
		t.Fatalf("上传后租约失效的重试次数 %d", puts)
	}
	postTrackExec(t, ctx, pool, "UPDATE tracks SET status='classified' WHERE id=$1", enroll)
	apply(enroll)
	if again := verify(enroll, "enrolled", 2); again.UUID != log.UUID {
		t.Fatal("重投改变识别日志")
	}

	matched := seedClassifiedFaceTrack(t, ctx, pool, camera, root, photo.Data)
	apply(matched)
	if got := verify(matched, "matched", 1); got.SubjectID == nil || *got.SubjectID != *log.SubjectID || got.Score != 1 {
		t.Fatalf("首轮匹配: %+v", got)
	}
	r.model = "empty"
	score = .149
	unmatched := seedClassifiedFaceTrack(t, ctx, pool, camera, root, photo.Data)
	apply(unmatched)
	verify(unmatched, "unmatched", 2)
	noFace := seedClassifiedFaceTrack(t, ctx, pool, camera, root)
	apply(noFace)
	verify(noFace, "no_face", 1)

	failed := seedClassifiedFaceTrack(t, ctx, pool, camera, root, photo.Data)
	modelOverride = "wrong"
	worker.options.policy.maxAttempts = 2
	apply(failed)
	requireTrackStatus(t, ctx, pool, failed, "classified")
	postTrackExec(t, ctx, pool, "UPDATE tracks SET next_attempt_at=now() WHERE id=$1", failed)
	apply(failed)
	requireTrackStatus(t, ctx, pool, failed, "failed")
	var reason string
	if err := pool.QueryRow(ctx, "SELECT last_error FROM tracks WHERE id=$1", failed).Scan(&reason); err != nil || !strings.Contains(reason, "模型不匹配") {
		t.Fatalf("失败原因 %q，%v", reason, err)
	}
	for query, want := range map[string]int{
		"SELECT count(*) FROM subjects": 1, "SELECT count(*) FROM face_templates": 1, "SELECT count(*) FROM face_embeddings": 1,
		"SELECT count(*) FROM recognition_logs": 4, "SELECT count(*) FROM domain_events WHERE type='recognition.created'": 4,
		"SELECT count(*) FROM domain_events WHERE type='subject.auto_enrolled'": 1, "SELECT count(*) FROM track_images WHERE kind='face'": 3,
	} {
		var got int
		if err := pool.QueryRow(ctx, query).Scan(&got); err != nil || got != want {
			t.Fatalf("%s: %d != %d，%v", query, got, want, err)
		}
	}
}

func TestFaceRecognitionRealServices(t *testing.T) {
	alignment, embedding, quality, imagePath := os.Getenv("INVISISCAN_FACE_TEST_ALIGNMENT"), os.Getenv("INVISISCAN_FACE_TEST_EMBEDDING"), os.Getenv("INVISISCAN_FACE_TEST_QUALITY"), os.Getenv("INVISISCAN_FACE_TEST_IMAGE")
	if alignment == "" || embedding == "" || quality == "" || imagePath == "" {
		t.Skip("设置三个人脸服务地址和一张有脸的 JPEG 以运行真实推理")
	}
	ctx, dsn, pool := postTrackPostgres(t)
	b, _ := newFaceTestBucket(t)
	t.Setenv("AWS_REGION", "test-region")
	t.Setenv("AWS_ACCESS_KEY_ID", "integration")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "integration")
	root := t.TempDir()
	cfg := config.Config{DatabaseURL: dsn, StartupTimeout: 5 * time.Second, PostTrackTimeout: 30 * time.Second, BlobRoot: root, MaxMessageBytes: 16 << 20,
		FaceRecognitionEnabled: true, FaceAlignmentTarget: alignment, FaceEmbeddingTarget: embedding, FaceQualityTarget: quality,
		FaceTemplateBucket: "faces", FaceS3Endpoint: b.server.URL, FaceS3PathStyle: true, FaceModel: "adaface_ir50_ms1mv2", MatchThreshold: .35, EnrollThreshold: .349, EnrollMinQuality: .15}
	options, closeServices, err := configuredPostTrack(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer closeServices()
	s := store.New(pool)
	camera := recoveryCamera(t, ctx, pool, "real-face-worker")
	photo, err := os.ReadFile(imagePath)
	if err != nil {
		t.Fatal(err)
	}
	id := seedClassifiedFaceTrack(t, ctx, pool, camera, root, photo)
	worker := newPostTrackWorker(s, camera, "real-face-worker", options)
	lease := requirePostTrackClaim(t, ctx, s, camera, worker.stages(), "real-face-worker")
	if err := worker.handleClaim(ctx, lease, time.Now().Add(cfg.PostTrackTimeout)); err != nil {
		t.Fatal(err)
	}
	log, err := s.GetRecognitionLog(ctx, id, "face")
	if err != nil || log.Decision != "enrolled" || log.Rounds != 2 || log.MatchedTemplateID == nil {
		t.Fatalf("真实服务识别日志 %+v，%v", log, err)
	}
	var qualityScore float32
	var vectorText string
	if err := pool.QueryRow(ctx, `SELECT ft.quality,fe.embedding::text FROM face_templates ft JOIN face_embeddings fe ON fe.template_id=ft.id WHERE ft.id=$1 AND fe.status='ready'`, *log.MatchedTemplateID).Scan(&qualityScore, &vectorText); err != nil {
		t.Fatal(err)
	}
	var vector pgvector.Vector
	if err := vector.Scan(vectorText); err != nil || len(vector.Slice()) != 512 {
		t.Fatalf("真实特征: %v", err)
	}
	t.Logf("真实推理：判定 %s，轮数 %d，模板质量 %.6f，相似度 %.6f，向量维度 %d", log.Decision, log.Rounds, qualityScore, log.Score, len(vector.Slice()))
}

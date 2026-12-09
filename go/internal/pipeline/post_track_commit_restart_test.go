package pipeline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	pb "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/blob"
	"github.com/Squid2333/invisiscan-ai/go/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPostTrackCommitRestart(t *testing.T) {
	ctx, dsn, pool := postTrackPostgres(t)
	s := store.New(pool)
	for _, boundary := range []string{"seg-before-commit", "enroll-before-commit", "enroll-after-commit"} {
		t.Run(boundary, func(t *testing.T) {
			camera := recoveryCamera(t, ctx, pool, boundary)
			root := t.TempDir()
			bucket, _ := newFaceTestBucket(t)
			data := testFaceJPEG(t, 112).Data
			id := seedClassificationTrack(t, ctx, s, camera, root, 20, []int32{3}, data)
			track, err := s.GetTrack(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			var initialSubjects, initialVectors int
			if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM subjects), (SELECT count(*) FROM face_embeddings)`).Scan(&initialSubjects, &initialVectors); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(root, "boundary")
			process := func(mode string) *exec.Cmd {
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPostTrackCommitChild$")
				cmd.Env = append(os.Environ(), "INVISISCAN_COMMIT_TEST_MODE="+mode, "INVISISCAN_COMMIT_TEST_DSN="+dsn,
					"INVISISCAN_COMMIT_TEST_BUCKET="+bucket.server.URL, "INVISISCAN_COMMIT_TEST_ROOT="+root,
					"INVISISCAN_COMMIT_TEST_CAMERA="+strconv.FormatInt(camera, 10), "INVISISCAN_COMMIT_TEST_TRACK="+strconv.FormatInt(id, 10))
				return cmd
			}
			killAtCommitBoundary(t, ctx, process(boundary), marker)
			segmentKey := fmt.Sprintf("tracks/%s/seg/00003.jpg", track.UUID)
			segmentPath := filepath.Join(root, filepath.FromSlash(segmentKey))
			staged, err := os.ReadFile(segmentPath)
			if err != nil || !bytes.Equal(data, staged) {
				t.Fatalf("中断前必须已发布分割图: %v", err)
			}
			segmentInfo, err := os.Stat(segmentPath)
			if err != nil {
				t.Fatal(err)
			}
			var originalKey, originalLog string
			var leaseUntil time.Time
			if boundary == "enroll-after-commit" {
				log, err := s.GetRecognitionLog(ctx, id, "face")
				if err != nil {
					t.Fatal(err)
				}
				originalLog = log.UUID
			} else {
				stage := "classified"
				kind := "face"
				stages := store.PostTrackStages{Indoor: true}
				if boundary == "seg-before-commit" {
					stage, stages = "ended", store.PostTrackStages{Ended: true}
					kind = "seg"
				}
				if err := pool.QueryRow(ctx, "SELECT locked_until FROM tracks WHERE id=$1 AND status=$2", id, stage).Scan(&leaseUntil); err != nil {
					t.Fatal(err)
				}
				if _, err := s.ClaimPostTrack(ctx, camera, stages, "提前认领", time.Minute); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("租约有效时不应被重领: %v", err)
				}
				var leaked int
				if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM face_templates WHERE source_track_id=$1)
					+ (SELECT count(*) FROM recognition_logs WHERE track_id=$1)
					+ (SELECT count(*) FROM domain_events WHERE payload->>'track_uuid'=$2)
					+ (SELECT count(*) FROM track_images WHERE track_id=$1 AND kind=$3)`, id, track.UUID, kind).Scan(&leaked); err != nil || leaked != 0 {
					t.Fatalf("提交前记录泄漏: %d %v", leaked, err)
				}
				var subjects, vectors int
				if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM subjects), (SELECT count(*) FROM face_embeddings)`).Scan(&subjects, &vectors); err != nil || subjects != initialSubjects || vectors != initialVectors {
					t.Fatalf("提交前主体或特征泄漏: %d %d %v", subjects, vectors, err)
				}
			}
			bucket.mu.Lock()
			for key, original := range bucket.files {
				originalKey = key
				if !bytes.Equal(original, data) {
					t.Error("上传原图字节改变")
				}
			}
			bucket.mu.Unlock()
			if (originalKey != "") != (boundary != "seg-before-commit") {
				t.Fatal("对象写入时机与中断点不符")
			}
			if output, err := process("resume").CombinedOutput(); err != nil {
				t.Fatalf("恢复失败: %v\n%s", err, output)
			}
			if after, err := os.Stat(segmentPath); err != nil || !os.SameFile(segmentInfo, after) {
				t.Fatalf("重试未复用已发布的分割图: %v", err)
			}
			log, err := s.GetRecognitionLog(ctx, id, "face")
			if err != nil || log.Decision != "enrolled" || log.Rounds != 2 || log.SubjectID == nil || log.MatchedTemplateID == nil ||
				(originalLog != "" && log.UUID != originalLog) {
				t.Fatalf("恢复后的登记日志: %+v %v", log, err)
			}
			var updated time.Time
			if err := pool.QueryRow(ctx, "SELECT updated_at FROM tracks WHERE id=$1 AND status='identified' AND locked_by IS NULL", id).Scan(&updated); err != nil || updated.Before(leaseUntil) {
				t.Fatalf("轨迹状态或恢复时间不符: %v %v", updated, err)
			}
			var images, logs, subjects, templates, vectors, events int
			if err := pool.QueryRow(ctx, `SELECT
				(SELECT count(*) FROM track_images WHERE track_id=$1 AND kind='seg' AND object_key=$2),
				(SELECT count(*) FROM recognition_logs WHERE track_id=$1 AND modality='face'),
				(SELECT count(*) FROM subjects WHERE id=$3 AND kind='unknown'),
				(SELECT count(*) FROM face_templates WHERE source_track_id=$1),
				(SELECT count(*) FROM face_embeddings fe JOIN face_templates ft ON ft.id=fe.template_id WHERE ft.source_track_id=$1 AND fe.status='ready'),
				(SELECT count(*) FROM domain_events WHERE payload->>'track_uuid'=$4)`, id, segmentKey, *log.SubjectID, track.UUID).
				Scan(&images, &logs, &subjects, &templates, &vectors, &events); err != nil ||
				images != 1 || logs != 1 || subjects != 1 || templates != 1 || vectors != 1 || events != 2 {
				t.Fatalf("恢复结果计数: 图=%d 日志=%d 主体=%d 模板=%d 特征=%d 事件=%d，%v", images, logs, subjects, templates, vectors, events, err)
			}
			bucket.mu.Lock()
			defer bucket.mu.Unlock()
			wantPuts := 1
			if boundary == "enroll-before-commit" {
				wantPuts = 2
			}
			if len(bucket.files) != 1 || bucket.puts != wantPuts || (originalKey != "" && !bytes.Equal(bucket.files[originalKey], data)) {
				t.Fatalf("对象未按原键复用，桶中对象 %d，写入尝试 %d", len(bucket.files), bucket.puts)
			}
		})
	}
}

// killAtCommitBoundary 只在子进程报告已到达指定边界后发送 SIGKILL。
func killAtCommitBoundary(t *testing.T, ctx context.Context, cmd *exec.Cmd, marker string) {
	t.Helper()
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var exitErr error
	go func() { exitErr = cmd.Wait(); close(done) }()
	defer func() {
		_ = cmd.Process.Kill()
		<-done
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		select {
		case <-done:
			t.Fatalf("子进程提前退出: %v\n%s", exitErr, &output)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-done
	var exited *exec.ExitError
	if !errors.As(exitErr, &exited) || exited.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("子进程未在预期边界被终止: %v\n%s", exitErr, &output)
	}
}

func TestPostTrackCommitChild(t *testing.T) {
	mode := os.Getenv("INVISISCAN_COMMIT_TEST_MODE")
	if mode == "" {
		t.Skip("由提交边界测试启动")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, os.Getenv("INVISISCAN_COMMIT_TEST_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	t.Setenv("AWS_REGION", "test-region")
	t.Setenv("AWS_ACCESS_KEY_ID", "integration")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "integration")
	objects, err := blob.OpenS3(ctx, "faces", os.Getenv("INVISISCAN_COMMIT_TEST_BUCKET"), true)
	if err != nil {
		t.Fatal(err)
	}
	root := os.Getenv("INVISISCAN_COMMIT_TEST_ROOT")
	camera, err := strconv.ParseInt(os.Getenv("INVISISCAN_COMMIT_TEST_CAMERA"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	id, err := strconv.ParseInt(os.Getenv("INVISISCAN_COMMIT_TEST_TRACK"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	s := store.New(pool)
	image := testFaceJPEG(t, 112)
	segment := &trackClassification{blobRoot: root, maxBytes: 1 << 20, timeout: time.Second,
		classifier: classifyCall(func(context.Context, *pb.ClassifyTrajectoryRequest) (*pb.ClassifyTrajectoryResponse, error) {
			return &pb.ClassifyTrajectoryResponse{Category: "indoor"}, nil
		}), segmenter: segmentCall(func(context.Context, *pb.SegmentBodiesRequest) (*pb.SegmentBodiesResponse, error) {
			return &pb.SegmentBodiesResponse{Results: []*pb.SegmentResult{{Image: image}}}, nil
		})}
	vector := make([]float32, 512)
	vector[0] = 1
	recognition := &faceRecognition{objects: objects, blobRoot: root, model: mode, maxBytes: 1 << 20,
		matchThreshold: .35, enrollThreshold: .349, minQuality: .15,
		alignment: alignFacesCall(func(*pb.AlignFacesRequest) (*pb.AlignFacesResponse, error) {
			return &pb.AlignFacesResponse{Faces: []*pb.AlignedFace{{Found: true, Image: image}}}, nil
		}), quality: assessQualityCall(func(*pb.AssessQualityRequest) (*pb.AssessQualityResponse, error) {
			return &pb.AssessQualityResponse{Results: []*pb.QualityResult{{Quality: .8, Realigned: image}}}, nil
		})}
	// 每个子用例有独立的识别模型，确保测试轨迹进入自动登记分支。
	if mode == "resume" {
		if err := pool.QueryRow(ctx, "SELECT name FROM cameras WHERE id=$1", camera).Scan(&recognition.model); err != nil {
			t.Fatal(err)
		}
	}
	recognition.embedding = embedFacesCall(func(*pb.EmbedFacesRequest) (*pb.EmbedFacesResponse, error) {
		return &pb.EmbedFacesResponse{Model: recognition.model, Embeddings: []*pb.FaceEmbedding{{Ok: true, Vector: vector, Norm: 1}}}, nil
	})
	handlers := map[string]postTrackHandler{"ended": segment.handler(s), "classified": recognition.handler(s)}
	block := func(ctx context.Context) error {
		if err := os.WriteFile(filepath.Join(root, "boundary"), nil, 0600); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}
	if mode == "seg-before-commit" || mode == "enroll-before-commit" {
		stage := "classified"
		if mode == "seg-before-commit" {
			stage = "ended"
		}
		handler := handlers[stage]
		handlers[stage] = func(ctx context.Context, lease store.PostTrackLease) (store.PostTrackResult, error) {
			result, err := handler(ctx, lease)
			if err != nil {
				return result, err
			}
			persist := result.Persist
			result.Persist = func(ctx context.Context, tx *store.Store) error {
				if err := persist(ctx, tx); err != nil {
					return err
				}
				return block(ctx)
			}
			return result, nil
		}
	}
	policy := testPostTrackPolicy()
	policy.leaseFor = 3 * time.Second
	worker := newPostTrackWorker(s, camera, mode, postTrackOptions{handlers: handlers, policy: policy})
	if mode == "resume" {
		runCtx, stop := context.WithCancel(ctx)
		defer stop()
		done := make(chan error, 1)
		go func() { done <- worker.run(runCtx) }()
		requireTrackStatus(t, ctx, pool, id, "identified")
		stop()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		worker.notify()
		if err := worker.drain(ctx, worker.stages()); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := worker.drain(ctx, worker.stages()); err != nil {
		t.Fatal(err)
	}
	if mode == "enroll-after-commit" {
		requireTrackStatus(t, ctx, pool, id, "identified")
		_ = block(ctx)
	}
	t.Fatal("测试进程应在目标提交边界被终止")
}

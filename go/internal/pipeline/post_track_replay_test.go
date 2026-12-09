package pipeline

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	pb "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type postTrackInputFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Seq    int32  `json:"seq"`
}

type postTrackReplaySample struct {
	Sample        string               `json:"sample"`
	StartedAt     string               `json:"started_at"`
	FrameWidth    int32                `json:"frame_width"`
	FrameHeight   int32                `json:"frame_height"`
	Points        postTrackInputFile   `json:"points"`
	Body          []postTrackInputFile `json:"body"`
	HistoricalLog json.RawMessage      `json:"historical_log"`
}

type replayTemplate struct {
	PictureID int64  `json:"picture_id"`
	Identity  string `json:"identity"`
	Image     string `json:"file"`
	SHA256    string `json:"sha256"`
}

type postTrackRPCTrace struct {
	Method  string          `json:"method"`
	Request json.RawMessage `json:"request"`
	Reply   json.RawMessage `json:"reply"`
}

type replayRoundScore struct {
	Round      int     `json:"round"`
	Score      float32 `json:"score"`
	Templates  int     `json:"templates"`
	TemplateID int64   `json:"template_id,omitempty"`
}

// scoreReplayRounds 从真实特征回包和固定模板快照恢复两轮分数。
func scoreReplayRounds(t *testing.T, records []postTrackRPCTrace, templates []store.RecognitionTemplate) []replayRoundScore {
	t.Helper()
	var queries [2][][]float32
	round := 0
	for _, row := range records {
		switch row.Method {
		case pb.FaceQualityService_AssessQuality_FullMethodName:
			round = 1
		case pb.FaceEmbeddingService_EmbedFaces_FullMethodName:
			var reply pb.EmbedFacesResponse
			if err := protojson.Unmarshal(row.Reply, &reply); err != nil {
				t.Fatal(err)
			}
			for _, embedding := range reply.Embeddings {
				if embedding.Ok {
					queries[round] = append(queries[round], embedding.Vector)
				}
			}
		}
	}
	result := make([]replayRoundScore, 0, round+1)
	for i := 0; i <= round; i++ {
		if len(queries[i]) == 0 {
			continue
		}
		best, score := bestFaceTemplate(queries[i], templates)
		row := replayRoundScore{Round: i + 1, Score: score, Templates: len(templates)}
		if best != nil {
			row.TemplateID = best.ID
		}
		result = append(result, row)
	}
	return result
}

// replayRPCTrace 在测试调用边界保存真实请求和回包，生产 worker 仍使用原入口。
func replayRPCTrace(records *[]postTrackRPCTrace) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, conn *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if err := invoke(ctx, method, req, reply, conn, opts...); err != nil {
			return err
		}
		var row postTrackRPCTrace
		row.Method = method
		var err error
		encoder := protojson.MarshalOptions{UseProtoNames: true}
		if row.Request, err = encoder.Marshal(req.(proto.Message)); err != nil {
			return err
		}
		if row.Reply, err = encoder.Marshal(reply.(proto.Message)); err != nil {
			return err
		}
		*records = append(*records, row)
		return nil
	}
}

// replayInput 核对清单里的哈希，再把完全相同的字节交给回放。
func replayInput(t *testing.T, root string, file postTrackInputFile) []byte {
	t.Helper()
	if !filepath.IsLocal(file.Path) {
		t.Fatalf("无效的相对输入路径 %q", file.Path)
	}
	data, err := os.ReadFile(filepath.Join(root, file.Path))
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprintf("%x", sha256.Sum256(data)) != file.SHA256 {
		t.Fatalf("输入哈希变化: %q", file.Path)
	}
	return data
}

// seedPostTrackReplay 还原 TXT 的原始点顺序。旧 TXT 没保存逐点时间，导入时间仅用于隔离库排序。
func seedPostTrackReplay(t *testing.T, ctx context.Context, s *store.Store, camera int64, source, local string, sample postTrackReplaySample) int64 {
	t.Helper()
	started, err := time.Parse(time.RFC3339Nano, sample.StartedAt)
	if err != nil {
		t.Fatal(err)
	}
	records := csv.NewReader(bytes.NewReader(replayInput(t, source, sample.Points)))
	rows, err := records.ReadAll()
	if err != nil || len(rows) == 0 {
		t.Fatalf("旧轨迹 TXT: %v", err)
	}
	track := store.ConfirmedTrack{CameraID: camera, EventUUID: uuid.NewString(), TrackUUID: uuid.NewString(), TrackerID: 1, StartedAt: started, ClockSource: "fallback_local"}
	for seq, row := range rows {
		if len(row) < 7 {
			t.Fatalf("第 %d 行缺少画幅", seq)
		}
		var box [4]int32
		for i := range box {
			v, err := strconv.ParseInt(row[i], 10, 32)
			if err != nil {
				t.Fatal(err)
			}
			box[i] = int32(v)
		}
		depth, err := strconv.ParseFloat(row[4], 32)
		if err != nil || row[5] != strconv.Itoa(int(sample.FrameHeight)) || row[6] != strconv.Itoa(int(sample.FrameWidth)) {
			t.Fatalf("第 %d 行深度或画幅不符: %v", seq, err)
		}
		track.Points = append(track.Points, store.Point{Seq: int32(seq), FrameTime: started.Add(time.Duration(seq) * time.Millisecond), BBoxX: box[0], BBoxY: box[1], BBoxW: box[2], BBoxH: box[3], Depth: float32(depth)})
	}
	for _, body := range sample.Body {
		key := fmt.Sprintf("tracks/%s/body/%05d.jpg", track.TrackUUID, body.Seq)
		path := filepath.Join(local, key)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, replayInput(t, source, body), 0600); err != nil {
			t.Fatal(err)
		}
		track.Images = append(track.Images, store.TrackImage{Kind: "body", Seq: body.Seq, ObjectKey: key})
	}
	created, err := s.CreateConfirmedTrack(ctx, track)
	if err != nil {
		t.Fatal(err)
	}
	if ended, err := s.EndTrack(ctx, created.TrackID, "confirmed", "lost", track.Points[len(rows)-1].FrameTime); err != nil || !ended {
		t.Fatalf("写入结束轨迹: %v", err)
	}
	return created.TrackID
}

// seedReplayTemplates 从同一组原图计算新底库的无损对齐特征，并保留旧模板 ID。
func seedReplayTemplates(t *testing.T, ctx context.Context, pool *pgxpool.Pool, r *faceRecognition, path string) {
	t.Helper()
	if path == "" {
		return
	}
	var manifest struct {
		Templates []replayTemplate `json:"templates"`
	}
	readReplayJSON(t, path, &manifest)
	root := filepath.Dir(path)
	for _, tpl := range manifest.Templates {
		if !filepath.IsLocal(tpl.Image) {
			t.Fatalf("无效的模板图路径 %q", tpl.Image)
		}
		data := replayInput(t, root, postTrackInputFile{Path: tpl.Image, SHA256: tpl.SHA256})
		encoding := pb.Image_ENCODING_JPEG
		if bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
			encoding = pb.Image_ENCODING_PNG
		}
		aligned, err := r.alignment.AlignFaces(ctx, &pb.AlignFacesRequest{Lossless: true, Images: []*pb.Image{{Encoding: encoding, Data: data}}})
		if err != nil {
			t.Fatal(err)
		}
		if !aligned.GetFaces()[0].GetFound() {
			continue
		}
		features, err := r.embedFaces(ctx, []*pb.Image{aligned.GetFaces()[0].GetImage()})
		if err != nil || len(features) != 1 {
			t.Fatalf("模板 %d 提特征失败: %v", tpl.PictureID, err)
		}
		var subject, template int64
		postTrackExec(t, ctx, pool, `INSERT INTO subjects(uuid,kind,external_id) VALUES(gen_random_uuid(),'unknown',$1) ON CONFLICT(external_id) DO NOTHING`, tpl.Identity)
		if err := pool.QueryRow(ctx, "SELECT id FROM subjects WHERE external_id=$1", tpl.Identity).Scan(&subject); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `INSERT INTO face_templates(uuid,subject_id,object_key,source,legacy_picture_id)
			VALUES(gen_random_uuid(),$1,gen_random_uuid()::text,'legacy_import',$2) RETURNING id`, subject, tpl.PictureID).Scan(&template); err != nil {
			t.Fatal(err)
		}
		postTrackExec(t, ctx, pool, `INSERT INTO face_embeddings(template_id,model_name,status,embedding,norm)
			VALUES($1,$2,'ready',$3::text::vector,$4)`, template, r.model, pgvector.NewVector(features[0].Vector).String(), features[0].Norm)
	}
}

// readReplayJSON 通过文件路径将同一批样本交给旧、新两个入口。
func readReplayJSON(t *testing.T, path string, dst any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, dst); err != nil {
		t.Fatal(err)
	}
}

func TestPostTrackArchiveReplay(t *testing.T) {
	manifestPath, output := os.Getenv("INVISISCAN_REPLAY_MANIFEST"), os.Getenv("INVISISCAN_REPLAY_OUTPUT")
	if manifestPath == "" || output == "" || os.Getenv("INVISISCAN_TESTCONTAINERS") != "1" {
		t.Skip("设置回放清单、私有输出目录和 Testcontainers 开关")
	}
	var manifest struct {
		Root    string                  `json:"root"`
		Samples []postTrackReplaySample `json:"samples"`
	}
	readReplayJSON(t, manifestPath, &manifest)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	_, pool := startRecoveryPostgres(t, ctx, "../../..")
	s := store.New(pool)
	local := t.TempDir()
	_, bucket := newFaceTestBucket(t)
	var records []postTrackRPCTrace
	dial := func(key string) *grpc.ClientConn {
		t.Helper()
		value := os.Getenv("INVISISCAN_REPLAY_" + key)
		if value == "" {
			t.Fatalf("缺少回放服务地址 %s", key)
		}
		conn, err := grpc.NewClient(value, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithUnaryInterceptor(replayRPCTrace(&records)),
			grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(16<<20), grpc.MaxCallSendMsgSize(16<<20)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	c := &trackClassification{blobRoot: local, maxBytes: 16 << 20, timeout: 3 * time.Minute, classifier: pb.NewTrajectoryClassificationServiceClient(dial("CLASSIFICATION")),
		segmenter: pb.NewBodySegmentationServiceClient(dial("SEGMENTATION"))}
	r := &faceRecognition{blobRoot: local, objects: bucket, maxBytes: 16 << 20, model: "adaface_ir50_ms1mv2", matchThreshold: .35, enrollThreshold: .349, minQuality: .15,
		alignment: pb.NewFaceAlignmentServiceClient(dial("ALIGNMENT")), embedding: pb.NewFaceEmbeddingServiceClient(dial("EMBEDDING")), quality: pb.NewFaceQualityServiceClient(dial("QUALITY"))}
	seedReplayTemplates(t, ctx, pool, r, os.Getenv("INVISISCAN_REPLAY_TEMPLATES"))
	name := os.Getenv("INVISISCAN_REPLAY_SAMPLE")
	for _, sample := range manifest.Samples {
		if sample.Sample != name {
			continue
		}
		camera := recoveryCamera(t, ctx, pool, "post-track-replay")
		postTrackExec(t, ctx, pool, "UPDATE cameras SET width=$1,height=$2 WHERE id=$3", sample.FrameWidth, sample.FrameHeight, camera)
		id := seedPostTrackReplay(t, ctx, s, camera, manifest.Root, local, sample)
		templates, err := s.RecognitionFaceTemplates(ctx, r.model)
		if err != nil {
			t.Fatal(err)
		}
		records = nil
		policy := testPostTrackPolicy()
		policy.leaseFor = 4 * time.Minute
		worker := newPostTrackWorker(s, camera, "历史回放", postTrackOptions{classifier: c, recognition: r, policy: policy})
		if err := worker.drain(ctx, worker.stages()); err != nil {
			t.Fatal(err)
		}
		var status, category, failure string
		if err := pool.QueryRow(ctx, "SELECT status,coalesce(category,''),coalesce(last_error,'') FROM tracks WHERE id=$1", id).Scan(&status, &category, &failure); err != nil {
			t.Fatal(err)
		}
		images, err := s.ListTrackImages(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		result := map[string]any{"sample": sample.Sample, "status": status, "category": category, "failure": failure, "images": images, "rpc": records,
			"historical_log": sample.HistoricalLog, "template_manifest": os.Getenv("INVISISCAN_REPLAY_TEMPLATES"), "round_scores": scoreReplayRounds(t, records, templates)}
		if log, err := s.GetRecognitionLog(ctx, id, "face"); err == nil {
			result["log"] = log
			if log.MatchedTemplateID != nil {
				var pictureID *int64
				var identity *string
				if err := pool.QueryRow(ctx, `SELECT ft.legacy_picture_id,s.external_id FROM face_templates ft JOIN subjects s ON s.id=ft.subject_id WHERE ft.id=$1`, *log.MatchedTemplateID).Scan(&pictureID, &identity); err != nil {
					t.Fatal(err)
				}
				result["picture_id"], result["identity"] = pictureID, identity
			}
			if status != "identified" {
				t.Fatalf("识别有日志但轨迹状态为 %q", status)
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
		data, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(output, data, 0600); err != nil {
			t.Fatal(err)
		}
		if failure != "" || (status == "classified" || status == "ended") || (category == "indoor" && result["log"] == nil) {
			t.Fatalf("回放未完成: %q %q %q", status, category, failure)
		}
		t.Logf("%s 完成 %s/%s，记录 %d 次真实 RPC", sample.Sample, category, status, len(records))
		return
	}
	t.Fatalf("清单中没有样本 %q", name)
}

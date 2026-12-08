package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	pb "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/store"
	"google.golang.org/grpc"
)

type alignFacesCall func(*pb.AlignFacesRequest) (*pb.AlignFacesResponse, error)

func (f alignFacesCall) AlignFaces(_ context.Context, req *pb.AlignFacesRequest, _ ...grpc.CallOption) (*pb.AlignFacesResponse, error) {
	return f(req)
}

type embedFacesCall func(*pb.EmbedFacesRequest) (*pb.EmbedFacesResponse, error)

func (f embedFacesCall) EmbedFaces(_ context.Context, req *pb.EmbedFacesRequest, _ ...grpc.CallOption) (*pb.EmbedFacesResponse, error) {
	return f(req)
}

type assessQualityCall func(*pb.AssessQualityRequest) (*pb.AssessQualityResponse, error)

func (f assessQualityCall) AssessQuality(_ context.Context, req *pb.AssessQualityRequest, _ ...grpc.CallOption) (*pb.AssessQualityResponse, error) {
	return f(req)
}

func testFaceJPEG(t *testing.T, width int) *pb.Image {
	t.Helper()
	var data bytes.Buffer
	if err := jpeg.Encode(&data, image.NewGray(image.Rect(0, 0, width, 112)), nil); err != nil {
		t.Fatal(err)
	}
	return &pb.Image{Encoding: pb.Image_ENCODING_JPEG, Width: int32(width), Height: 112, Data: data.Bytes()}
}

func testFaceSegments(t *testing.T, root string, n int) []store.TrackImage {
	t.Helper()
	var rows []store.TrackImage
	for i := range n {
		key := fmt.Sprintf("seg-%d.jpg", i)
		if err := os.WriteFile(filepath.Join(root, key), testFaceJPEG(t, i+120).Data, 0600); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, store.TrackImage{Kind: "seg", ObjectKey: key, Seq: int32(i)})
	}
	return rows
}

func TestFaceRecognitionAlignment(t *testing.T) {
	root := t.TempDir()
	segments := testFaceSegments(t, root, 18)
	hit := testFaceJPEG(t, 112)
	var batches []int
	r := faceRecognition{blobRoot: root, maxBytes: 16 << 20, alignment: alignFacesCall(func(req *pb.AlignFacesRequest) (*pb.AlignFacesResponse, error) {
		batches = append(batches, len(req.Images))
		reply := &pb.AlignFacesResponse{}
		for _, img := range req.Images {
			found := img.Width != 121 && img.Width != 136
			reply.Faces = append(reply.Faces, &pb.AlignedFace{Found: found, Image: hit})
		}
		return reply, nil
	})}
	output := &stagedTrackImages{root: root}
	defer output.cleanup()
	faces, err := r.alignTrack(context.Background(), "tag", append(segments, store.TrackImage{Kind: "body"}), output)
	if err != nil || !slices.Equal(batches, []int{16, 2}) || len(faces) != 16 || faces[1].segment.Seq != 2 ||
		output.images[1].ObjectKey != "tracks/tag/face/00002.jpg" || output.images[15].Seq != 17 {
		t.Fatalf("对齐批次、无脸位置或对象键不符: %v，%+v，%v", batches, output.images, err)
	}
	if got, err := r.decide(context.Background(), nil, nil); err != nil || got.decision != "no_face" || got.rounds != 1 || got.score != 0 {
		t.Fatalf("无脸判定: %+v %v", got, err)
	}
}

func TestFaceRecognitionDecisions(t *testing.T) {
	root := t.TempDir()
	segments := testFaceSegments(t, root, 1)
	first, realigned := testFaceJPEG(t, 112), testFaceJPEG(t, 113)
	faces := []trackFace{{segment: segments[0], aligned: first}}
	template := []store.RecognitionTemplate{{ID: 10, SubjectID: 20, Vector: []float32{1}}}
	for _, tc := range []struct {
		name                                                          string
		first, second, quality                                        float32
		emptyTemplates, emptyQuality, firstFail, secondFail, badModel bool
		want                                                          string
		rounds                                                        int16
	}{
		{name: "首轮命中", first: .35001, want: "matched", rounds: 1},
		{name: "两轮等号", first: .35, second: .349, quality: .1, want: "matched", rounds: 2},
		{name: "低质量", first: .35, second: .34899, quality: .1499, want: "unmatched", rounds: 2},
		{name: "空底库质量等号", emptyTemplates: true, quality: .15, want: "enrolled", rounds: 2},
		{name: "首轮无特征", firstFail: true, second: .7, quality: .8, want: "matched", rounds: 2},
		{name: "质量空回包", emptyQuality: true, want: "unmatched", rounds: 2},
		{name: "二轮单项失败", secondFail: true, quality: .8, want: "unmatched", rounds: 2},
		{name: "模型不匹配", badModel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			r := faceRecognition{blobRoot: root, maxBytes: 1 << 20, model: "wanted", matchThreshold: .35, enrollThreshold: .349, minQuality: .15}
			r.embedding = embedFacesCall(func(req *pb.EmbedFacesRequest) (*pb.EmbedFacesResponse, error) {
				second := req.Faces[0] == realigned
				value, fail, model := tc.first, tc.firstFail, "wanted"
				if second {
					value, fail = tc.second, tc.secondFail
				}
				if tc.badModel {
					model = "wrong"
				}
				return &pb.EmbedFacesResponse{Model: model, Embeddings: []*pb.FaceEmbedding{{Ok: !fail, Vector: []float32{value}}}}, nil
			})
			r.quality = assessQualityCall(func(req *pb.AssessQualityRequest) (*pb.AssessQualityResponse, error) {
				calls++
				if len(req.Faces) != 1 || req.Faces[0].Width != 120 {
					t.Fatal("质量评估未用原始 seg")
				}
				if tc.emptyQuality {
					return &pb.AssessQualityResponse{}, nil
				}
				return &pb.AssessQualityResponse{Results: []*pb.QualityResult{{Quality: tc.quality, Realigned: realigned}}}, nil
			})
			active := template
			if tc.emptyTemplates {
				active = nil
			}
			got, err := r.decide(context.Background(), faces, active)
			if tc.badModel {
				if err == nil || !strings.Contains(err.Error(), "模型不匹配") {
					t.Fatalf("期望模型错误: %v", err)
				}
				return
			}
			if err != nil || got.decision != tc.want || got.rounds != tc.rounds || int(got.rounds)-1 != calls {
				t.Fatalf("判定不符 %+v，质量调用 %d 次: %v", got, calls, err)
			}
			if tc.want == "enrolled" && (got.score != 0 || got.best.Realigned != realigned || got.feature == nil) {
				t.Fatalf("登记图与特征不一致: %+v", got)
			}
		})
	}
}

func TestFaceRecognitionQualitySampling(t *testing.T) {
	root := t.TempDir()
	var faces []trackFace
	for _, seg := range testFaceSegments(t, root, 41) {
		faces = append(faces, trackFace{segment: seg})
	}
	var batchWidths []int32
	first := &pb.QualityResult{Quality: .7, InputIndex: 9}
	second := &pb.QualityResult{Quality: .7, InputIndex: 0}
	r := faceRecognition{blobRoot: root, maxBytes: 16 << 20, quality: assessQualityCall(func(req *pb.AssessQualityRequest) (*pb.AssessQualityResponse, error) {
		var selected *pb.QualityResult
		if len(batchWidths) == 0 {
			selected = first
		} else {
			selected = second
		}
		for _, img := range req.Faces {
			batchWidths = append(batchWidths, img.Width)
		}
		return &pb.AssessQualityResponse{Results: []*pb.QualityResult{selected}}, nil
	})}
	best, err := r.bestQuality(context.Background(), faces)
	if err != nil || best != first || len(batchWidths) != 20 || batchWidths[1] != 122 || batchWidths[19] != 158 {
		t.Fatalf("质量抽样或同分选择不符：%v，%v，%v", batchWidths, best, err)
	}
}

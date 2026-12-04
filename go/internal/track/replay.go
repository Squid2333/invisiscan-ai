package track

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
)

const boxTolerance = 1e-3

type goldenManifest struct {
	FormatVersion int                   `json:"format_version"`
	FrameRate     int                   `json:"frame_rate"`
	MaxTimeLost   int                   `json:"max_time_lost"`
	FeatureDim    int                   `json:"feature_dim"`
	Cases         map[string]goldenCase `json:"cases"`
}

type goldenCase struct {
	SHA256 string `json:"sha256"`
	Frames int    `json:"frames"`
}

type goldenFrame struct {
	Input struct {
		Seq         int         `json:"seq"`
		Reset       bool        `json:"reset"`
		SourceIndex *int        `json:"source_index"`
		GMC         [][]float64 `json:"gmc"`
		Detections  []struct {
			Box   []float32 `json:"xyxy"`
			Score float32   `json:"score"`
			ReID  []float32 `json:"reid"`
		} `json:"detections"`
	} `json:"input"`
	Expected *replayState `json:"expected"`
}

// replayState 与 3.1 的黄金文件使用相同的字段和轨迹行布局。
type replayState struct {
	Frame      int          `json:"tracker_frame"`
	Rows       [][8]float32 `json:"rows"`
	Tracked    []replayID   `json:"tracked"`
	LostIDs    []int        `json:"lost_ids"`
	RemovedIDs []int        `json:"removed_ids"`
}

type replayID struct {
	ID        int  `json:"id"`
	Activated bool `json:"activated"`
}

// ReplayReport 记录每段的比对结果。某段分叉时，其余段仍会从各自的重置帧开始。
type ReplayReport struct {
	Passed       bool         `json:"passed"`
	BoxTolerance float64      `json:"box_tolerance_px"`
	Cases        []caseReport `json:"cases"`
}

type caseReport struct {
	Name         string           `json:"name"`
	Frames       int              `json:"frames"`
	Checked      int              `json:"checked_frames"`
	MaxBoxError  float64          `json:"max_box_error_px"`
	FirstProblem *frameDifference `json:"first_difference,omitempty"`
}

type frameDifference struct {
	Seq          int                `json:"seq"`
	SourceIndex  *int               `json:"source_index,omitempty"`
	Field        string             `json:"field"`
	Expected     replayState        `json:"expected"`
	Actual       replayState        `json:"actual"`
	Associations []associationTrace `json:"go_associations"`
}

// ReplayGolden 校验清单和样本哈希，再逐帧比较 Go 输出。
func ReplayGolden(directory string) (ReplayReport, error) {
	data, err := os.ReadFile(filepath.Join(directory, "manifest.json"))
	if err != nil {
		return ReplayReport{}, err
	}
	var manifest goldenManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return ReplayReport{}, fmt.Errorf("解析黄金数据清单: %w", err)
	}
	if manifest.FormatVersion != 1 || manifest.FrameRate != 15 ||
		manifest.MaxTimeLost != maxTimeLost || manifest.FeatureDim <= 0 || len(manifest.Cases) == 0 {
		return ReplayReport{}, fmt.Errorf("黄金数据清单的格式或跟踪参数不匹配")
	}

	report := ReplayReport{Passed: true, BoxTolerance: boxTolerance}
	names := make([]string, 0, len(manifest.Cases))
	for name := range manifest.Cases {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if name == "" || name == "." || name == ".." || filepath.Base(name) != name {
			return ReplayReport{}, fmt.Errorf("无效的样本名称 %q", name)
		}
		result, err := replayFile(filepath.Join(directory, name+".jsonl"), name, manifest.Cases[name], manifest.FeatureDim)
		if err != nil {
			return ReplayReport{}, err
		}
		report.Cases = append(report.Cases, result)
		report.Passed = report.Passed && result.FirstProblem == nil
	}
	return report, nil
}

// replayFile 先检验整份文件，再从头读取，确保诊断对应清单中那份数据。
func replayFile(path, name string, spec goldenCase, featureDim int) (caseReport, error) {
	file, err := os.Open(path)
	if err != nil {
		return caseReport{}, err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return caseReport{}, err
	}
	if hex.EncodeToString(hash.Sum(nil)) != spec.SHA256 {
		return caseReport{}, fmt.Errorf("%s: SHA256 与清单不符", path)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return caseReport{}, err
	}
	return replayCase(file, name, spec.Frames, featureDim)
}

// replayCase 用一条独立跟踪器回放一段序列。出现分叉后保留当帧代价并停止该段。
func replayCase(in io.Reader, name string, frames, featureDim int) (caseReport, error) {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(nil, 16<<20)
	result := caseReport{Name: name, Frames: frames}
	var tracker Tracker
	previousSeq := 0
	for scanner.Scan() {
		var frame goldenFrame
		if err := json.Unmarshal(scanner.Bytes(), &frame); err != nil {
			return caseReport{}, fmt.Errorf("%s 第 %d 行: %w", name, result.Checked+1, err)
		}
		if frame.Expected == nil || frame.Input.Seq <= previousSeq || (previousSeq == 0 && !frame.Input.Reset) {
			return caseReport{}, fmt.Errorf("%s 第 %d 行: 帧号、重置点或参考输出无效", name, result.Checked+1)
		}
		detections, warp, err := frame.trackerInput(featureDim)
		if err != nil {
			return caseReport{}, fmt.Errorf("%s seq=%d: %w", name, frame.Input.Seq, err)
		}
		if frame.Input.Reset {
			tracker.Reset()
		}
		traces := make([]associationTrace, 0, 2)
		output := tracker.update(detections, warp, func(trace associationTrace) {
			traces = append(traces, trace)
		})
		actual := tracker.replayState(output)
		result.Checked++
		field, errorPX := compareReplay(*frame.Expected, actual)
		result.MaxBoxError = max(result.MaxBoxError, errorPX)
		if field != "" {
			result.FirstProblem = &frameDifference{
				Seq: frame.Input.Seq, SourceIndex: frame.Input.SourceIndex, Field: field,
				Expected: *frame.Expected, Actual: actual, Associations: traces,
			}
			return result, nil
		}
		previousSeq = frame.Input.Seq
	}
	if err := scanner.Err(); err != nil {
		return caseReport{}, fmt.Errorf("%s: %w", name, err)
	}
	if result.Checked == 0 || result.Checked != frames {
		return caseReport{}, fmt.Errorf("%s: 实际 %d 帧，清单要求 %d 帧", name, result.Checked, frames)
	}
	return result, nil
}

// trackerInput 校验 JSON 文件里的矩阵和框，防止错误数据扰乱关联。
func (f goldenFrame) trackerInput(featureDim int) ([]Detection, Affine, error) {
	var warp Affine
	if len(f.Input.GMC) != 2 || len(f.Input.GMC[0]) != 3 || len(f.Input.GMC[1]) != 3 {
		return nil, warp, fmt.Errorf("GMC 必须为 2×3 矩阵")
	}
	for i := range warp {
		copy(warp[i][:], f.Input.GMC[i])
	}
	detections := make([]Detection, 0, len(f.Input.Detections))
	for i, det := range f.Input.Detections {
		if len(det.Box) != 4 || det.Score < 0 || det.Score > 1 {
			return nil, warp, fmt.Errorf("第 %d 个检测框或分数无效", i)
		}
		if det.Score >= MinDetectionScore {
			nonzero := slices.ContainsFunc(det.ReID, func(value float32) bool { return value != 0 })
			if len(det.ReID) != featureDim || !nonzero {
				return nil, warp, fmt.Errorf("第 %d 个高分框的 ReID 向量无效", i)
			}
		}
		detections = append(detections, Detection{Box: Box(det.Box), Score: det.Score, ReID: det.ReID})
	}
	return detections, warp, nil
}

// replayState 转换成旧版输出布局。轨迹顺序保留，ID 集合按升序比较。
func (t *Tracker) replayState(output FrameResult) replayState {
	state := replayState{
		Frame: t.frame, Rows: make([][8]float32, 0, len(output.Tracks)),
		Tracked: make([]replayID, 0, len(t.tracked)), LostIDs: make([]int, 0, len(t.lost)),
		RemovedIDs: append([]int{}, output.RemovedIDs...),
	}
	for _, tr := range output.Tracks {
		state.Rows = append(state.Rows, [8]float32{
			tr.Box[0], tr.Box[1], tr.Box[2], tr.Box[3], float32(tr.ID), tr.Score, 0, float32(tr.DetectionIndex),
		})
	}
	for _, tr := range t.tracked {
		state.Tracked = append(state.Tracked, replayID{ID: tr.id, Activated: tr.activated})
	}
	for _, tr := range t.lost {
		state.LostIDs = append(state.LostIDs, tr.id)
	}
	slices.Sort(state.LostIDs)
	state.LostIDs = slices.Compact(state.LostIDs)
	return state
}

// compareReplay 先核对配对结果和生命周期，再比较同一条轨迹的平滑框。
func compareReplay(expected, actual replayState) (string, float64) {
	switch {
	case expected.Frame != actual.Frame:
		return "tracker_frame", 0
	case len(expected.Rows) != len(actual.Rows):
		return "rows.length", 0
	}
	for i, row := range expected.Rows {
		if row[4] != actual.Rows[i][4] {
			return fmt.Sprintf("rows[%d].track_id", i), 0
		}
		if row[5] != actual.Rows[i][5] || row[6] != actual.Rows[i][6] || row[7] != actual.Rows[i][7] {
			return fmt.Sprintf("rows[%d].detection", i), 0
		}
	}
	switch {
	case !slices.Equal(expected.Tracked, actual.Tracked):
		return "tracked", 0
	case !slices.Equal(expected.LostIDs, actual.LostIDs):
		return "lost_ids", 0
	case !slices.Equal(expected.RemovedIDs, actual.RemovedIDs):
		return "removed_ids", 0
	}
	var maxError float64
	firstField := ""
	for i, row := range expected.Rows {
		for axis := range 4 {
			diff := math.Abs(float64(actual.Rows[i][axis]) - float64(row[axis]))
			maxError = max(maxError, diff)
			if firstField == "" && !(diff <= boxTolerance) {
				firstField = fmt.Sprintf("rows[%d].box[%d]", i, axis)
			}
		}
	}
	return firstField, maxError
}

package track

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

const ciGolden = "fixtures/golden"

// TestReplayGolden 用旧版生成的人工序列运行纯 Go 回归。
func TestReplayGolden(t *testing.T) {
	report, err := ReplayGolden(ciGolden)
	if err != nil {
		t.Fatal(err)
	}
	if !report.Passed {
		data, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		t.Fatalf("黄金数据出现差异：\n%s", data)
	}
	for _, result := range report.Cases {
		t.Logf("%s：%d 帧，框坐标最大误差为 %g 像素", result.Name, result.Checked, result.MaxBoxError)
	}
}

// TestReplayFirstDifference 改写第三帧的期望轨迹 ID，核对首处差异和当时的配对依据。
func TestReplayFirstDifference(t *testing.T) {
	content, err := os.ReadFile(filepath.Join(ciGolden, "crossing-reid.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(content), []byte("\n"))
	var frame goldenFrame
	if err := json.Unmarshal(lines[2], &frame); err != nil {
		t.Fatal(err)
	}
	frame.Expected.Rows[0][4] = 99
	mutated, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	lines[2] = mutated

	result, err := replayCase(bytes.NewReader(bytes.Join(lines, []byte("\n"))), "crossing-reid", len(lines), 512)
	if err != nil {
		t.Fatal(err)
	}
	diff := result.FirstProblem
	if result.Checked != 3 || diff == nil || diff.Seq != 3 || diff.Field != "rows[0].track_id" {
		t.Fatalf("未定位到第三帧的轨迹 ID：%+v", result)
	}
	if len(diff.Associations) != 2 {
		t.Fatalf("应该保留两轮关联：%+v", diff.Associations)
	}
	first := diff.Associations[0]
	if first.Stage != "confirmed_or_lost" || !slices.Equal(first.TrackIDs, []int{1, 2}) ||
		!slices.Equal(first.DetectionIndices, []int{0, 1}) ||
		!slices.Equal(first.Matches, [][2]int{{0, 1}, {1, 0}}) || first.Limit != .8 {
		t.Fatalf("第一轮关联记录不符：%+v", first)
	}
	want := [][]float64{{0.3417453169822693, 0}, {0, 0.37507277727127075}}
	for i, row := range want {
		for j, value := range row {
			assertClose(t, first.Costs[i][j], value, 1e-7)
		}
	}
}

// TestReplayBoxTolerance 固定允许的小幅坐标变化，以及超过容差时报告的坐标位置。
func TestReplayBoxTolerance(t *testing.T) {
	expected := replayState{Rows: [][8]float32{{20, 20, 60, 100, 1, .9, 0, 0}}}
	actual := replayState{Rows: slices.Clone(expected.Rows)}
	actual.Rows[0][1] += .0005
	if field, errorPX := compareReplay(expected, actual); field != "" || !(errorPX > 0 && errorPX < boxTolerance) {
		t.Fatalf("容差内应当通过：%q，%g", field, errorPX)
	}
	actual.Rows[0][1] += .002
	if field, errorPX := compareReplay(expected, actual); field != "rows[0].box[1]" || errorPX <= boxTolerance {
		t.Fatalf("超差应报告具体坐标：%q，%g", field, errorPX)
	}
}

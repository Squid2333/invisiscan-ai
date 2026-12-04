package track

import (
	"math"
	"slices"
	"testing"
)

// identity 表示本帧没有相机运动，用它隔离跟踪状态和相机运动的影响。
var identity = Affine{{1, 0, 0}, {0, 1, 0}}

// TestKalmanGMC 用旧版 SciPy 的结果核对非对角协方差及修正后的速度。
func TestKalmanGMC(t *testing.T) {
	state := newKalmanXYWH([4]float64{30, 60, 40, 80})
	if state.cov[0][0] != 16 || state.cov[1][1] != 64 || state.cov[4][4] != 6.25 || state.cov[5][5] != 25 {
		t.Fatalf("初始协方差使用了错误的宽高：%v", state.cov)
	}
	state.predict()
	state.applyGMC(Affine{{0.98, -0.10, 4}, {0.10, 0.98, -3}})
	state.update([4]float64{35, 61, 37, 79})
	want := [8]float64{
		34.33148310962983, 60.378976798282665, 36.51847346490168, 79.26924824166132,
		1.6503531213404368, 0.37594685673396866, 1.2663032059289712, -0.7454170853187341,
	}
	for i, value := range want {
		assertClose(t, state.mean[i], value, 1e-10)
	}
	assertClose(t, state.cov[0][1], -0.095776203901095, 1e-10)
	assertClose(t, state.cov[5][5], 19.403139252157306, 1e-10)
}

// TestGMCLayout 检查平移只作用于中心，线性部分也作用于宽高及速度。
func TestGMCLayout(t *testing.T) {
	state := newKalmanXYWH([4]float64{10, 20, 30, 40})
	copy(state.mean[4:], []float64{5, 6, 7, 8})
	state.applyGMC(Affine{{2, 1, 7}, {0, 3, -4}})
	want := [8]float64{47, 56, 100, 120, 16, 18, 22, 24}
	if state.mean != want {
		t.Fatalf("仿射布局：got %v, want %v", state.mean, want)
	}
	assertClose(t, state.cov[0][1], 48, 1e-10)
}

// TestLAPJV 锁住阈值边界、等代价顺序、矩形和空矩阵，期望值取自 lap 0.5.12。
func TestLAPJV(t *testing.T) {
	tests := []struct {
		name  string
		costs [][]float64
		cols  int
		limit float64
		want  assignment
	}{
		{"无轨迹", nil, 2, .8, assignment{cols: []int{0, 1}}},
		{"无检测", [][]float64{{}, {}}, 0, .8, assignment{rows: []int{0, 1}}},
		{"等于门限", [][]float64{{.8}}, 1, .8, assignment{matches: [][2]int{{0, 0}}}},
		{"超过门限", [][]float64{{math.Nextafter(.8, 1)}}, 1, .8, assignment{rows: []int{0}, cols: []int{0}}},
		{"允许不匹配", [][]float64{{0, .42}, {.42, .85}}, 2, .8,
			assignment{matches: [][2]int{{0, 0}}, rows: []int{1}, cols: []int{1}}},
		{"列较多", [][]float64{{.6, .3, .4}, {.2, .6, .1}}, 3, .7,
			assignment{matches: [][2]int{{0, 1}, {1, 2}}, cols: []int{0}}},
		{"行较多", [][]float64{{.08, .48, .48}, {.22, .28, .25}, {.03, .62, .44}, {.07, .66, .21}}, 3, .8,
			assignment{matches: [][2]int{{1, 1}, {2, 0}, {3, 2}}, rows: []int{0}}},
		{"等代价顺序", [][]float64{{0, 0}, {0, 0}}, 2, .8, assignment{matches: [][2]int{{0, 1}, {1, 0}}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := assign(tc.costs, tc.cols, tc.limit)
			if !slices.Equal(got.matches, tc.want.matches) || !slices.Equal(got.rows, tc.want.rows) || !slices.Equal(got.cols, tc.want.cols) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestAssociationCosts 检查外观只在 IoU 近邻内生效，分数融合使用原始检测分数。
func TestAssociationCosts(t *testing.T) {
	det := testDetection(0, 0.5)
	tr := (&Tracker{}).newTrack(newCandidate(det, 0))
	assertClose(t, float64(iouDistance(det.Box, Box{20, 20, 60, 100})), 2.0/3, 1e-7)
	assertClose(t, float64(fuseScore(.25, .5)), .625, 1e-7)
	assertClose(t, cosineDistance([]float32{1, 0}, []float32{0, 1}), 1, 1e-12)
	assertClose(t, associationCost(tr, newCandidate(det, 0)), 0, 1e-12)
	away := testDetection(30, 0.5)
	assertClose(t, associationCost(tr, newCandidate(away, 0)), 13.0/14, 1e-7)
}

// TestTrackerLifecycle 验证低分框、高分局部索引、未激活轨迹及严格超过 9 帧的移除条件。
func TestTrackerLifecycle(t *testing.T) {
	var tracker Tracker
	step := func(detections ...Detection) FrameResult { return tracker.Update(detections, identity) }
	low := testDetection(50, math.Nextafter32(MinDetectionScore, 0))
	person := testDetection(0, MinDetectionScore)
	// 低分框排在原始输入第一位，跟踪输出的索引仍从保留的第一个高分框算起。
	if got := step(low, person).Tracks; len(got) != 1 || got[0].ID != 1 || got[0].DetectionIndex != 0 {
		t.Fatalf("第 1 帧门限或索引错误：%+v", got)
	}
	if got := step(person, testDetection(100, .95)).Tracks; len(got) != 1 {
		t.Fatalf("未确认轨迹提前输出：%+v", got)
	}
	if got := step(person).RemovedIDs; !slices.Equal(got, []int{2}) {
		t.Fatalf("未确认轨迹未移除：%v", got)
	}
	step()
	if got := step(person).Tracks; len(got) != 1 || got[0].ID != 1 {
		t.Fatalf("短暂丢失后没有恢复原 ID：%+v", got)
	}
	for i := range maxTimeLost {
		if got := step().RemovedIDs; !slices.Equal(got, []int{2}) {
			t.Fatalf("第 %d 个空帧提前移除：%v", i+1, got)
		}
	}
	if got := step().RemovedIDs; !slices.Equal(got, []int{1, 2}) {
		t.Fatalf("超过丢失期没有移除：%v", got)
	}
	// 旧版在下一帧才把本帧移除项从 lost 列表剔除。
	step()
	if got := step(person).Tracks; len(got) != 0 {
		t.Fatalf("新 ID 提前输出：%+v", got)
	}
	if got := step(person).Tracks; len(got) != 1 || got[0].ID != 3 {
		t.Fatalf("重新确认的 ID 不符：%+v", got)
	}
	tracker.Reset()
	if got := step(person); len(got.Tracks) != 1 || got.Tracks[0].ID != 1 || len(got.RemovedIDs) != 0 {
		t.Fatalf("重置后遗留旧状态：%+v", got)
	}
}

// TestDeduplicateTracks 检查重叠轨迹用实际跨度比较，等长时保留丢失侧。
func TestDeduplicateTracks(t *testing.T) {
	var tracker Tracker
	a := tracker.newTrack(newCandidate(testDetection(0, .9), 0))
	b := tracker.newTrack(newCandidate(testDetection(0, .9), 0))
	tracked, lost := deduplicate([]*tracklet{a}, []*tracklet{b})
	if len(tracked) != 0 || !slices.Equal(lost, []*tracklet{b}) {
		t.Fatalf("等长轨迹保留了错误一侧：%v %v", tracked, lost)
	}
	a.lastFrame++
	tracked, lost = deduplicate([]*tracklet{a}, []*tracklet{b})
	if len(lost) != 0 || !slices.Equal(tracked, []*tracklet{a}) {
		t.Fatalf("没有保留较长轨迹：%v %v", tracked, lost)
	}
}

// testDetection 创建同宽高和同外观的检测框，便于单独改变位置或分数。
func testDetection(x, score float32) Detection {
	return Detection{Box: Box{x, 20, x + 40, 100}, Score: score, ReID: []float32{3, 4}}
}

// assertClose 使用绝对容差，也会拒绝非有限结果。
func assertClose(t *testing.T, got, want, tolerance float64) {
	t.Helper()
	if !(math.Abs(got-want) <= tolerance) {
		t.Fatalf("got %.14g, want %.14g ± %g", got, want, tolerance)
	}
}

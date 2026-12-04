// Package track 实现人体 BoT-SORT 的关联和状态更新。ReID 与 GMC 由感知服务提供。
package track

import "slices"

const (
	// 旧版用 display_fps=15 和 track_buffer=18 计算丢失期。
	maxTimeLost = 15 * 18 / 30
	// MinDetectionScore 同时决定跟踪候选和输出行的高分框索引。
	MinDetectionScore = float32(0.1)
	matchThreshold    = 0.8
	confirmThreshold  = 0.7
)

// Box 用推理图像的连续坐标存放 x1、y1、x2、y2。
type Box [4]float32

// Detection 是过滤后的人体检测。ReID 与检测框一一对应。
type Detection struct {
	Box   Box
	Score float32
	ReID  []float32
}

// Result 是已激活轨迹的输出，Box 是平滑后的框。
// DetectionIndex 从零开始，只在本帧分数达到 0.1 的检测框里编号。
type Result struct {
	Box            Box
	ID             int
	Score          float32
	DetectionIndex int
}

// FrameResult 按旧版轨迹顺序返回输出和截至本帧的累计移除 ID。
type FrameResult struct {
	Tracks     []Result
	RemovedIDs []int
}

// trackState 表示轨迹当前在跟踪、丢失或已移除。
// 是否已激活是另一项属性，刚创建的轨迹可以已在跟踪但尚未激活。
type trackState uint8

const (
	stateTracked trackState = iota
	stateLost
	stateRemoved
)

// tracklet 记录从首次分配 ID 到最后一次匹配的轨迹信息。
type tracklet struct {
	id         int
	state      trackState
	activated  bool
	startFrame int
	lastFrame  int
	score      float32
	index      int
	feature    []float32
	filter     kalmanXYWH
}

// candidate 是本帧的一个高分框。box 用于算重叠，measurement 用于修正卡尔曼状态。
type candidate struct {
	box         Box
	measurement [4]float64
	score       float32
	index       int
	feature     []float32
}

// Tracker 保存一路视频的状态。零值从第一个跟踪帧开始。
type Tracker struct {
	frame, lastID          int
	tracked, lost, removed []*tracklet
}

// Reset 开始独立的新序列，按旧版从 ID 1 重新分配。
func (t *Tracker) Reset() {
	*t = Tracker{}
}

// newCandidate 将角点坐标转成左上角与宽高，再算出测量所需的中心点。
// 中间保留旧版的 float32 舍入，避免代价靠近门限时改变分配。
func newCandidate(det Detection, index int) candidate {
	w, h := det.Box[2]-det.Box[0], det.Box[3]-det.Box[1]
	cx := (det.Box[0] + det.Box[2]) / 2
	cy := (det.Box[1] + det.Box[3]) / 2
	x := float32(float64(cx) - float64(w)/2)
	y := float32(float64(cy) - float64(h)/2)
	feature := slices.Clone(det.ReID)
	// 旧版初始化时依次归一化当前向量及其平滑向量，两者此时共享数据。
	normalizeFeature(feature)
	normalizeFeature(feature)
	return candidate{
		box:         Box{x, y, x + w, y + h},
		measurement: [4]float64{float64(x + w/2), float64(y + h/2), float64(w), float64(h)},
		score:       det.Score,
		index:       index,
		feature:     feature,
	}
}

// box 从状态中心和尺寸取旧版输出框。新轨迹的初始均值使用 float32 运算。
func (t *tracklet) box() Box {
	x, y, w, h := t.filter.mean[0], t.filter.mean[1], t.filter.mean[2], t.filter.mean[3]
	left, top := x-w/2, y-h/2
	if t.filter.initial {
		x1, y1 := float32(left), float32(top)
		return Box{x1, y1, x1 + float32(w), y1 + float32(h)}
	}
	return Box{float32(left), float32(top), float32(left + w), float32(top + h)}
}

// predict 对丢失轨迹停止宽高速度，仍延续位置速度。
func (t *tracklet) predict() {
	if t.state != stateTracked {
		t.filter.mean[6], t.filter.mean[7] = 0, 0
	}
	t.filter.predict()
}

// correct 用匹配上的检测修正位置并激活轨迹。短暂丢失后找回也沿用原 ID 和起始帧。
func (t *tracklet) correct(det candidate, frame int) {
	t.filter.update(det.measurement)
	t.state, t.activated, t.lastFrame = stateTracked, true, frame
	t.score, t.index = det.score, det.index
	if len(det.feature) == 0 {
		return
	}
	fresh := slices.Clone(det.feature)
	normalizeFeature(fresh)
	if len(t.feature) != 0 {
		// 平滑向量保留 90% 的历史外观，降低单帧遮挡或姿态变化的影响。
		for i := range fresh {
			fresh[i] = 0.9*t.feature[i] + 0.1*fresh[i]
		}
	}
	normalizeFeature(fresh)
	t.feature = fresh
}

// newTrack 为未匹配的检测分配 ID。仅跟踪器的第 1 帧直接激活。
func (t *Tracker) newTrack(det candidate) *tracklet {
	t.lastID++
	return &tracklet{
		id: t.lastID, state: stateTracked, activated: t.frame == 1,
		startFrame: t.frame, lastFrame: t.frame, score: det.score, index: det.index,
		feature: det.feature, filter: newKalmanXYWH(det.measurement),
	}
}

// Update 处理一个跟踪帧。先匹配已确认和丢失轨迹，再用剩余检测确认新轨迹。
// 即使没有检测，已有轨迹仍需更新位置和丢失计数。
func (t *Tracker) Update(detections []Detection, warp Affine) FrameResult {
	return t.update(detections, warp, nil)
}

// update 运行一帧跟踪。离线回放可在每轮分配后取得诊断数据。
func (t *Tracker) update(detections []Detection, warp Affine, observe func(associationTrace)) FrameResult {
	t.frame++
	var high []candidate
	for _, det := range detections {
		// 旧版高低门限同为 0.1，第二阶段低分候选恒为空。
		if det.Score >= MinDetectionScore {
			high = append(high, newCandidate(det, len(high)))
		}
	}

	var confirmed, unconfirmed []*tracklet
	for _, tr := range t.tracked {
		if tr.activated {
			confirmed = append(confirmed, tr)
		} else {
			unconfirmed = append(unconfirmed, tr)
		}
	}
	pool := joinTracks(confirmed, t.lost)
	for _, tr := range pool {
		tr.predict()
		tr.filter.applyGMC(warp)
	}
	// 上一帧才创建、尚未确认的轨迹只应用相机运动，沿用旧版跳过速度预测的顺序。
	for _, tr := range unconfirmed {
		tr.filter.applyGMC(warp)
	}

	first := associate("confirmed_or_lost", pool, high, matchThreshold, observe)
	var activated, refound, lost, removed []*tracklet
	for _, match := range first.matches {
		tr := pool[match[0]]
		wasTracked := tr.state == stateTracked
		tr.correct(high[match[1]], t.frame)
		if wasTracked {
			activated = append(activated, tr)
		} else {
			refound = append(refound, tr)
		}
	}
	for _, i := range first.rows {
		tr := pool[i]
		if tr.state == stateTracked {
			tr.state = stateLost
			lost = append(lost, tr)
		}
	}

	// 未确认轨迹只使用第一轮剩下的检测，且采用更严格的匹配门限。
	remaining := make([]candidate, 0, len(first.cols))
	for _, i := range first.cols {
		remaining = append(remaining, high[i])
	}
	second := associate("unconfirmed", unconfirmed, remaining, confirmThreshold, observe)
	for _, match := range second.matches {
		tr := unconfirmed[match[0]]
		tr.correct(remaining[match[1]], t.frame)
		activated = append(activated, tr)
	}
	for _, i := range second.rows {
		tr := unconfirmed[i]
		tr.state = stateRemoved
		removed = append(removed, tr)
	}
	for _, i := range second.cols {
		activated = append(activated, t.newTrack(remaining[i]))
	}

	// 按最后一次匹配的帧计算，差值等于 9 时仍可找回。
	for _, tr := range t.lost {
		if t.frame-tr.lastFrame > maxTimeLost {
			tr.state = stateRemoved
			removed = append(removed, tr)
		}
	}
	t.reconcile(activated, refound, lost, removed)
	return t.result()
}

// reconcile 合并本帧状态，并用此前的移除列表清理丢失列表。
// 旧版在下一帧才把本帧刚移除的轨迹从丢失列表剔除。
func (t *Tracker) reconcile(activated, refound, lost, removed []*tracklet) {
	tracked := t.tracked[:0]
	for _, tr := range t.tracked {
		if tr.state == stateTracked {
			tracked = append(tracked, tr)
		}
	}
	t.tracked = joinTracks(tracked, activated)
	t.tracked = joinTracks(t.tracked, refound)
	t.lost = withoutTracks(t.lost, t.tracked)
	t.lost = append(t.lost, lost...)
	t.lost = withoutTracks(t.lost, t.removed)
	t.tracked, t.lost = deduplicate(t.tracked, t.lost)
	t.removed = append(t.removed, removed...)
	// 旧版累计超过 1000 条时只保留最近的 999 条。
	if n := len(t.removed); n > 1000 {
		t.removed = slices.Clone(t.removed[n-999:])
	}
}

// result 输出激活轨迹，并把旧版移除列表转成有序 ID 集合。
func (t *Tracker) result() FrameResult {
	var result FrameResult
	for _, tr := range t.tracked {
		if tr.activated {
			result.Tracks = append(result.Tracks, Result{
				Box: tr.box(), ID: tr.id, Score: tr.score, DetectionIndex: tr.index,
			})
		}
	}
	for _, tr := range t.removed {
		result.RemovedIDs = append(result.RemovedIDs, tr.id)
	}
	slices.Sort(result.RemovedIDs)
	result.RemovedIDs = slices.Compact(result.RemovedIDs)
	return result
}

// joinTracks 按左、右顺序合并，左边已出现的 ID 优先。
func joinTracks(left, right []*tracklet) []*tracklet {
	result := make([]*tracklet, 0, len(left)+len(right))
	result = append(result, left...)
	seen := make(map[int]bool, len(left)+len(right))
	for _, tr := range left {
		seen[tr.id] = true
	}
	for _, tr := range right {
		if !seen[tr.id] {
			result = append(result, tr)
			seen[tr.id] = true
		}
	}
	return result
}

// withoutTracks 保持左侧顺序，剔除右侧列出的 ID。
func withoutTracks(left, right []*tracklet) []*tracklet {
	excluded := make(map[int]bool, len(right))
	for _, tr := range right {
		excluded[tr.id] = true
	}
	result := left[:0]
	for _, tr := range left {
		if !excluded[tr.id] {
			result = append(result, tr)
		}
	}
	return result
}

// deduplicate 检查活动轨迹和丢失轨迹是否高度重叠。
// 两条轨迹重复时，比较从创建到最后一次匹配的帧跨度，等长时保留丢失的轨迹。
func deduplicate(tracked, lost []*tracklet) ([]*tracklet, []*tracklet) {
	dropTracked := make([]bool, len(tracked))
	dropLost := make([]bool, len(lost))
	for i, a := range tracked {
		for j, b := range lost {
			if iouDistance(a.box(), b.box()) < 0.15 {
				if a.lastFrame-a.startFrame > b.lastFrame-b.startFrame {
					dropLost[j] = true
				} else {
					dropTracked[i] = true
				}
			}
		}
	}
	return retainTracks(tracked, dropTracked), retainTracks(lost, dropLost)
}

// retainTracks 按去重标记原地压紧列表并保留顺序。
func retainTracks(tracks []*tracklet, drop []bool) []*tracklet {
	result := tracks[:0]
	for i, tr := range tracks {
		if !drop[i] {
			result = append(result, tr)
		}
	}
	return result
}

package track

import "math"

// 关联代价越小，表示检测框越可能属于该轨迹。

// iouDistance 用两个框的交集面积除以并集面积，再用 1 减去该比例。
// 坐标和面积沿用旧版 float32 运算，代价小表示两个框更重叠。
func iouDistance(a, b Box) float32 {
	width := max(0, min(a[2], b[2])-max(a[0], b[0]))
	height := max(0, min(a[3], b[3])-max(a[1], b[1]))
	intersection := width * height
	areaA := (a[2] - a[0]) * (a[3] - a[1])
	areaB := (b[2] - b[0]) * (b[3] - b[1])
	return 1 - intersection/(areaA+areaB-intersection+1e-7)
}

// normalizeFeature 把跟踪器持有的外观向量缩放到单位长度，便于比较方向。
func normalizeFeature(feature []float32) {
	var squares float64
	for _, value := range feature {
		x := float64(value)
		squares += x * x
	}
	norm := float32(math.Sqrt(squares))
	for i := range feature {
		feature[i] /= norm
	}
}

// cosineDistance 像旧版 SciPy 一样用双精度累计点积和范数。
func cosineDistance(a, b []float32) float64 {
	var product, aa, bb float64
	for i, value := range a {
		x, y := float64(value), float64(b[i])
		product += x * y
		aa += x * x
		bb += y * y
	}
	return max(0, min(2, 1-product/math.Sqrt(aa*bb)))
}

// fuseScore 降低低置信度检测的匹配优先级。先用检测分数缩小重叠相似度，再转回代价。
func fuseScore(distance, score float32) float32 {
	return 1 - (1-distance)*score
}

// associationCost 先按原始框重叠判断两者是否足够近。足够近且外观相似时，
// 再让外观和融合后的重叠代价一起决定匹配。
func associationCost(t *tracklet, d candidate) float64 {
	distance := iouDistance(t.box(), d.box)
	fused := float64(fuseScore(distance, d.score))
	if distance > 0.5 || len(t.feature) == 0 || len(d.feature) == 0 {
		return fused
	}
	// 余弦距离范围是 0 到 2。旧版除以 2 后再和外观门限比较。
	appearance := cosineDistance(t.feature, d.feature) / 2
	// 用 float64 保留旧版 1 - appearance_thresh 的舍入。
	appearanceThreshold := 0.8
	if appearance > 1-appearanceThreshold {
		return fused
	}
	return min(fused, appearance)
}

// associationTrace 记录关联时的真实输入和求解结果。行列索引从零开始。
type associationTrace struct {
	Stage            string      `json:"stage"`
	TrackIDs         []int       `json:"track_ids"`
	DetectionIndices []int       `json:"detection_indices"`
	Costs            [][]float64 `json:"costs"`
	Limit            float64     `json:"limit"`
	Matches          [][2]int    `json:"matches"`
	UnmatchedRows    []int       `json:"unmatched_rows"`
	UnmatchedCols    []int       `json:"unmatched_cols"`
}

// associate 构造轨迹行、候选框列的代价矩阵，保留两边原有顺序。
func associate(stage string, tracks []*tracklet, detections []candidate, limit float64, observe func(associationTrace)) assignment {
	costs := make([][]float64, len(tracks))
	for i, tr := range tracks {
		costs[i] = make([]float64, len(detections))
		for j, det := range detections {
			costs[i][j] = associationCost(tr, det)
		}
	}
	result := assign(costs, len(detections), limit)
	if observe != nil {
		trace := associationTrace{
			Stage: stage, Costs: costs, Limit: limit,
			TrackIDs: make([]int, len(tracks)), DetectionIndices: make([]int, len(detections)),
			Matches: append([][2]int{}, result.matches...), UnmatchedRows: append([]int{}, result.rows...),
			UnmatchedCols: append([]int{}, result.cols...),
		}
		for i, tr := range tracks {
			trace.TrackIDs[i] = tr.id
		}
		for j, det := range detections {
			trace.DetectionIndices[j] = det.index
		}
		observe(trace)
	}
	return result
}

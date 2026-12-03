package track

import "math"

// 状态更新分为两步。先根据上一帧的位置和速度预测，再用本帧检测框修正。
// 两步都要更新协方差，它表示各分量的不确定程度及它们之间的关系。
const (
	positionWeight = 1.0 / 20
	velocityWeight = 1.0 / 160
)

// kalmanXYWH 的前四维是中心 x、中心 y、宽和高，后四维是各自的速度。
type kalmanXYWH struct {
	mean    [8]float64
	cov     [8][8]float64
	initial bool // 首次变换前，输出框按旧版 float32 坐标运算。
}

// newKalmanXYWH 沿用旧版按宽、高分别缩放的初始误差。
func newKalmanXYWH(measurement [4]float64) kalmanXYWH {
	state := kalmanXYWH{initial: true}
	for axis, value := range measurement {
		state.mean[axis] = value
		size := measurement[2+axis%2]
		pos, vel := 2*positionWeight*size, 10*velocityWeight*size
		state.cov[axis][axis] = pos * pos
		state.cov[axis+4][axis+4] = vel * vel
	}
	return state
}

// predict 按一个跟踪帧推进，并用推进前的框宽高计算过程噪声。
func (s *kalmanXYWH) predict() {
	s.initial = false
	previous := s.cov
	// 位置加上速度后，位置与其他分量的协方差也要加上对应的速度项。
	// 行代表左侧分量，列代表右侧分量，所以两个方向都要处理。
	for i := range s.cov {
		for j := range s.cov[i] {
			value := previous[i][j]
			if i < 4 {
				value += previous[i+4][j]
			}
			if j < 4 {
				value += previous[i][j+4]
				if i < 4 {
					value += previous[i+4][j+4]
				}
			}
			s.cov[i][j] = value
		}
	}
	for axis := range 4 {
		size := s.mean[2+axis%2]
		pos, vel := positionWeight*size, velocityWeight*size
		s.cov[axis][axis] += pos * pos
		s.cov[axis+4][axis+4] += vel * vel
	}
	for axis := range 4 {
		s.mean[axis] += s.mean[axis+4]
	}
}

// update 用检测框修正预测值。增益决定检测框与预测值各占多少权重。
func (s *kalmanXYWH) update(measurement [4]float64) {
	var projected, lower [4][4]float64
	var innovation [4]float64
	// 检测框只观测中心和宽高。取协方差的左上 4×4，再加检测噪声。
	for i := range 4 {
		copy(projected[i][:], s.cov[i][:4])
		std := positionWeight * s.mean[2+i%2]
		projected[i][i] += std * std
		innovation[i] = measurement[i] - s.mean[i]
		for j := 0; j <= i; j++ {
			value := projected[i][j]
			for k := 0; k < j; k++ {
				value -= lower[i][k] * lower[j][k]
			}
			if i == j {
				lower[i][j] = math.Sqrt(value)
			} else {
				lower[i][j] = value / lower[j][j]
			}
		}
	}

	// 沿用旧版的 Cholesky 分解和两次三角求解。GMC 会让 x、y 产生交叉项，
	// 因此这里需要解完整的 4×4 方程。
	var gain [8][4]float64
	for i := range gain {
		var forward [4]float64
		for j := range 4 {
			value := s.cov[i][j]
			for k := 0; k < j; k++ {
				value -= lower[j][k] * forward[k]
			}
			forward[j] = value / lower[j][j]
		}
		for j := 3; j >= 0; j-- {
			value := forward[j]
			for k := j + 1; k < 4; k++ {
				value -= lower[k][j] * gain[i][k]
			}
			gain[i][j] = value / lower[j][j]
		}
		var correction float64
		for j := range 4 {
			correction += gain[i][j] * innovation[j]
		}
		s.mean[i] += correction
	}

	// 使用检测框修正后，减去这次观测消除的不确定性。
	for i := range s.cov {
		var cross [4]float64
		for j := range 4 {
			for k := range 4 {
				cross[j] += gain[i][k] * projected[k][j]
			}
		}
		for j := range s.cov[i] {
			var correction float64
			for k := range 4 {
				correction += cross[k] * gain[j][k]
			}
			s.cov[i][j] -= correction
		}
	}
}

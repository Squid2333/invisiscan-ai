package track

// Affine 将上一帧坐标映射到当前帧。每行的前两列是线性变换，最后一列是平移。
type Affine [2][3]float64

// applyGMC 用感知服务估计的相机运动更新轨迹。线性变换作用于中心、宽高和两对速度，
// 平移只加到框中心。
func (s *kalmanXYWH) applyGMC(warp Affine) {
	s.initial = false
	old := s.cov
	// 对每个 2×2 协方差块分别计算 R × 原块 × R 的转置，
	// 这样连不同状态分量之间的相关性也会随画面一起变换。
	for i := 0; i < 8; i += 2 {
		x, y := s.mean[i], s.mean[i+1]
		s.mean[i] = warp[0][0]*x + warp[0][1]*y
		s.mean[i+1] = warp[1][0]*x + warp[1][1]*y
		for j := 0; j < 8; j += 2 {
			for r := range 2 {
				left0 := warp[r][0]*old[i][j] + warp[r][1]*old[i+1][j]
				left1 := warp[r][0]*old[i][j+1] + warp[r][1]*old[i+1][j+1]
				for c := range 2 {
					s.cov[i+r][j+c] = left0*warp[c][0] + left1*warp[c][1]
				}
			}
		}
	}
	s.mean[0] += warp[0][2]
	s.mean[1] += warp[1][2]
}

package pipeline

import (
	pb "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/track"
)

// botSortTracker 将感知回包接到 Go 跟踪器，再把已激活轨迹交给事件 FSM。
type botSortTracker struct {
	tracker track.Tracker
}

// Update 保留检测顺序。用高分框局部索引找回当前匹配检测的深度。
func (t *botSortTracker) Update(frame *pb.FrameResult) ([]observation, []int32) {
	warp := track.Affine{
		{frame.GmcWarp[0], frame.GmcWarp[1], frame.GmcWarp[2]},
		{frame.GmcWarp[3], frame.GmcWarp[4], frame.GmcWarp[5]},
	}
	inputs := make([]track.Detection, 0, len(frame.Detections))
	depths := make([]float32, 0, len(frame.Detections))
	for _, det := range frame.Detections {
		box := det.Box
		inputs = append(inputs, track.Detection{
			Box: track.Box{box.X1, box.Y1, box.X2, box.Y2}, Score: det.Score, ReID: det.ReidFeature,
		})
		if det.Score >= track.MinDetectionScore {
			depths = append(depths, det.Depth)
		}
	}
	result := t.tracker.Update(inputs, warp)
	outputs := make([]observation, 0, len(result.Tracks))
	for _, tr := range result.Tracks {
		outputs = append(outputs, observation{
			ID: int32(tr.ID), Score: tr.Score, Depth: depths[tr.DetectionIndex],
			Box: &pb.BBox{X1: tr.Box[0], Y1: tr.Box[1], X2: tr.Box[2], Y2: tr.Box[3]},
		})
	}
	removed := make([]int32, 0, len(result.RemovedIDs))
	for _, id := range result.RemovedIDs {
		removed = append(removed, int32(id))
	}
	return outputs, removed
}

import unittest

import numpy as np
import torch

from depth_filter import DepthFilter, DepthFilterConfig
from detector import PersonDetections


class DepthFilterTest(unittest.TestCase):
    def test_roi_is_configurable_and_fallback_is_per_stream(self):
        empty = PersonDetections(torch.empty((0, 4)), torch.empty(0), None)
        config = DepthFilterConfig(roi=(4, 3, 8, 6))
        session = DepthFilter(config)
        depth = np.zeros((3, 4), dtype=np.float32)
        depth[1, 2:] = [4, 8]
        invalid_depth = np.full_like(depth, np.nan)

        first = session.apply(empty, invalid_depth, scale_w=2, scale_h=3)
        valid = session.apply(empty, depth, scale_w=2, scale_h=3)
        fallback = session.apply(empty, invalid_depth, scale_w=2, scale_h=3)
        restarted = DepthFilter(config).apply(empty, invalid_depth, scale_w=2, scale_h=3)
        disabled = DepthFilter(DepthFilterConfig(roi=None)).apply(
            empty, depth, scale_w=2, scale_h=3
        )

        self.assertEqual((first.depth_gate, first.roi_depth_valid), (2.9, False))
        self.assertEqual((valid.depth_gate, valid.roi_depth_valid), (6.4, True))
        self.assertEqual((fallback.depth_gate, fallback.roi_depth_valid), (6.4, False))
        self.assertEqual((restarted.depth_gate, restarted.roi_depth_valid), (2.9, False))
        self.assertEqual((disabled.depth_gate, disabled.roi_depth_valid), (2.9, False))
        self.assertEqual(valid.boxes.shape, (0, 4))

    def test_mask_depth_filter_and_nms_keep_original_indices(self):
        boxes = torch.tensor([[0., 0., 4., 4.], [1., 0., 5., 4.], [1., 0., 5., 4.], [5., 0., 6., 4.]])
        scores = torch.tensor([0.8, 0.9, 0.7, 0.95])
        masks = torch.zeros((4, 4, 6), dtype=torch.bool)
        masks[0, :, 0] = True
        masks[1, :, 1] = True
        masks[2, :, 2] = True
        detections = PersonDetections(boxes, scores, masks)
        depth = np.tile(np.array([3, 5, 2, 0, 0, 0], dtype=np.float32), (4, 1))

        for mode, expected_indices in (("ge", [3, 1, 0]), ("le", [3, 2]), ("off", [3, 1, 0])):
            with self.subTest(mode=mode):
                result = DepthFilter(DepthFilterConfig(roi=None, mode=mode)).apply(
                    detections, depth, scale_w=1, scale_h=1
                )
                self.assertEqual(result.indices.tolist(), expected_indices)
                torch.testing.assert_close(
                    result.candidate_depths, torch.tensor([3., 5., 2., float("nan")]), equal_nan=True
                )
                torch.testing.assert_close(result.boxes, boxes[expected_indices])
                torch.testing.assert_close(result.depths, result.candidate_depths[expected_indices], equal_nan=True)

    def test_box_depth_without_masks_ignores_invalid_values(self):
        boxes = torch.tensor([[0., 0., 3., 2.]])
        depth = np.array([[4, 4, 5], [6, np.inf, 100]], dtype=np.float32)
        result = DepthFilter(DepthFilterConfig(roi=None)).apply(
            PersonDetections(boxes, torch.tensor([0.8]), None), depth, scale_w=1, scale_h=1
        )
        self.assertEqual(result.indices.tolist(), [0])
        self.assertEqual(result.depths.tolist(), [4.0])

import unittest
from pathlib import Path
from unittest.mock import Mock, patch

import numpy as np
import torch

from depth_filter import FilteredDetections
from reid import ReIDEncoder


class ReIDEncoderTest(unittest.TestCase):
    def test_features_follow_filtered_box_order_and_thresholds(self):
        model = Mock(return_value=[torch.tensor([0.0, 0.0])])
        model.model.model = [None, None, None]
        model.predictor.side_effect = [
            [torch.tensor([2.0, 3.0]), torch.tensor([4.0, 5.0])],
            [torch.tensor([6.0, 7.0])],
        ]
        with patch("reid.load_yolo", return_value=model):
            encoder = ReIDEncoder(Path("weights.pt"), device="cpu")
        self.assertEqual(encoder.dimension, 2)
        self.assertEqual(model.call_args.kwargs["embed"], [1])

        bgr = np.zeros((32, 32, 3), dtype=np.uint8)
        detections = FilteredDetections(
            boxes=torch.tensor(
                [[1.0, 1.0, 8.0, 9.0], [6.0, 4.0, 13.0, 18.0],
                 [9.0, 8.0, 15.0, 26.0], [21.0, 11.0, 27.0, 29.0]]
            ),
            scores=torch.tensor([0.09, 0.1, 0.095, 0.8]),
            depths=torch.zeros(4),
            indices=torch.tensor([4, 0, 8, 2]),
            candidate_depths=torch.zeros(9),
            depth_gate=2.9,
            roi_depth_valid=False,
        )
        features = encoder.extract(bgr, detections, track_low_thresh=0.09)
        self.assertIsNone(features[0])
        np.testing.assert_array_equal(features[1], [2.0, 3.0])
        np.testing.assert_array_equal(features[2], [6.0, 7.0])
        np.testing.assert_array_equal(features[3], [4.0, 5.0])
        self.assertEqual([len(call.args[0]) for call in model.predictor.call_args_list], [2, 1])

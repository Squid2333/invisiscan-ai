import importlib.util
from pathlib import Path
import unittest
from unittest.mock import patch

import numpy as np
import torch

from invisiscan.v1 import perception_pb2
from lstm import lstm_predict_varlen, preprocess_xywhd_lines
from server import TrajectoryClassificationService, trajectory_lines


ROOT = Path(__file__).resolve().parents[2]
LEGACY = ROOT / "legacy" / "RGBDSort"


class ClassificationTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        weights = LEGACY / "weights"
        cls.service = TrajectoryClassificationService(
            weights / "lstm.pth", weights / "lstm_norm.npz", weights / "lstm_labels.json", "cpu",
        )
        spec = importlib.util.spec_from_file_location("legacy_lstm", LEGACY / "LSTM" / "DoubleLSTM.py")
        cls.legacy = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(cls.legacy)
        cls.legacy_model = cls.legacy.load_LSTMmodel(
            weights / "lstm.pth", device="cpu", labels_path=weights / "lstm_labels.json",
        )

    def test_same_track_as_legacy_txt(self):
        for count in (14, 15, 26):
            with self.subTest(count=count):
                lines = [f"{40+i*4},{120-i*2},55,87,{0 if i == 0 else 3.5+i*.0345:.4f},1280,720"
                         for i in range(count)]
                request = perception_pb2.ClassifyTrajectoryRequest(frame_width=720, frame_height=1280)
                for line in lines:
                    x, y, w, h, depth, _, _ = map(float, line.split(","))
                    request.points.add(x=x, y=y, w=w, h=h, depth=depth)
                opts = dict(xy_is_center=False, d_p1=self.service.d_p1, d_p99=self.service.d_p99)
                np.testing.assert_array_equal(
                    preprocess_xywhd_lines(trajectory_lines(request), **opts),
                    self.legacy.preprocess_xywhd_lines(lines, **opts),
                )
                expected = self.legacy.lstm_predict_varlen(
                    self.legacy_model, lines, confidence_threshold=0.3, return_details=True, **opts,
                )
                response = self.service.ClassifyTrajectory(request, None)
                self.assertEqual(response.steps, count)
                self.assertEqual(response.category, expected[0])
                self.assertAlmostEqual(response.confidence, expected[1], places=7)
                self.assertEqual(dict(response.probs), expected[2])
                if count == 14:
                    self.assertEqual((response.category, response.confidence), ("pass", 0))
                    self.assertTrue(all(prob == 0 for prob in response.probs.values()))

    def test_threshold_at_and_around_point_three(self):
        lines = ["40,120,55,87,3.5,1280,720"] * 15
        for score, category in ((0.2999, "pass"), (0.3, "indoor"), (0.3001, "indoor")):
            with self.subTest(score=score):
                with patch("lstm.torch.softmax", return_value=torch.tensor([[score, 0.1]], dtype=torch.float64)):
                    actual, confidence, _ = lstm_predict_varlen(
                        self.service.model, lines, confidence_threshold=0.3, return_details=True,
                    )
                self.assertEqual((actual, confidence), (category, score))

import unittest
from unittest.mock import patch

import cv2
import numpy as np

from gmc import SparseOptFlowGMC


class SparseOptFlowGMCTest(unittest.TestCase):
    def setUp(self):
        rng = np.random.default_rng(23)
        self.frame = rng.integers(0, 256, (240, 320, 3), dtype=np.uint8)

    def shifted(self, x, y):
        return cv2.warpAffine(
            self.frame, np.float32([[1, 0, x], [0, 1, y]]), (320, 240)
        )

    def test_warp_maps_previous_frame_to_current_frame(self):
        session = SparseOptFlowGMC()
        np.testing.assert_array_equal(session.apply(self.frame), np.eye(2, 3))
        np.testing.assert_allclose(
            session.apply(self.shifted(8, -6)), [[1, 0, 8], [0, 1, -6]], atol=0.2
        )
        np.testing.assert_allclose(
            session.apply(self.shifted(12, -4)), [[1, 0, 4], [0, 1, 2]], atol=0.2
        )
        np.testing.assert_array_equal(
            SparseOptFlowGMC().apply(self.shifted(12, -4)), np.eye(2, 3)
        )

    def test_insufficient_points_advance_to_current_frame(self):
        session = SparseOptFlowGMC()
        session.apply(self.frame)
        points = np.zeros((1, 1, 2), dtype=np.float32)
        with patch("gmc.cv2.calcOpticalFlowPyrLK", return_value=(points, np.ones((1, 1)), None)):
            np.testing.assert_array_equal(session.apply(self.shifted(4, 0)), np.eye(2, 3))
        np.testing.assert_allclose(
            session.apply(self.shifted(8, 0)), [[1, 0, 4], [0, 1, 0]], atol=0.2
        )

    def test_failed_estimate_preserves_previous_frame(self):
        for failure in (None, cv2.error("模拟 OpenCV 估计失败")):
            with self.subTest(failure=failure):
                session = SparseOptFlowGMC()
                session.apply(self.frame)
                with patch(
                    "gmc.cv2.estimateAffinePartial2D",
                    return_value=(None, None),
                    side_effect=failure,
                ):
                    np.testing.assert_array_equal(session.apply(self.shifted(4, 0)), np.eye(2, 3))
                np.testing.assert_allclose(
                    session.apply(self.shifted(8, 0)), [[1, 0, 8], [0, 1, 0]], atol=0.2
                )

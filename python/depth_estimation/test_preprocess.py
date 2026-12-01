import unittest

import cv2
import numpy as np

from preprocess import prepare_frame


class PrepareFrameTest(unittest.TestCase):
    def test_resize_matches_legacy_pixels_and_coordinate_scales(self):
        rng = np.random.default_rng(42)
        for width, height, infer_width, infer_height in (
            (1440, 2560, 540, 960),
            (1001, 568, 960, 544),
        ):
            with self.subTest(width=width, height=height):
                original = rng.integers(0, 256, (height, width, 3), dtype=np.uint8)
                frame = prepare_frame(original.tobytes(), width, height)

                expected = cv2.resize(
                    original, (infer_width, infer_height), interpolation=cv2.INTER_LINEAR
                )
                np.testing.assert_array_equal(frame.bgr, expected)
                np.testing.assert_array_equal(frame.rgb, expected[:, :, ::-1])
                self.assertEqual(frame.scale_w, width / infer_width)
                self.assertEqual(frame.scale_h, height / infer_height)

    def test_limit_keeps_small_frames_and_zero_disables_resize(self):
        original = np.array([[[1, 2, 3], [10, 20, 30]]], dtype=np.uint8)
        for max_side in (0, 2, 960):
            with self.subTest(max_side=max_side):
                frame = prepare_frame(original.tobytes(), 2, 1, max_side)
                np.testing.assert_array_equal(frame.bgr, original)
                np.testing.assert_array_equal(
                    frame.rgb, np.array([[[3, 2, 1], [30, 20, 10]]], dtype=np.uint8)
                )
                self.assertEqual((frame.scale_w, frame.scale_h), (1.0, 1.0))

    def test_rejects_invalid_bgr24_dimensions_or_length(self):
        for width, height, data in ((-1, 1, bytes(6)), (0, 1, b""), (2, 1, bytes(5))):
            with self.subTest(width=width, height=height, length=len(data)):
                with self.assertRaises(ValueError):
                    prepare_frame(data, width, height)

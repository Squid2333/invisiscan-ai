"""在旧版 AdaFace 环境中，将已信任的训练检查点转换为纯张量权重。"""

from argparse import ArgumentParser

import torch


def main():
    """只导出旧版 load_pretrained_model 使用的模型参数。"""
    parser = ArgumentParser(description=__doc__)
    parser.add_argument("checkpoint")
    parser.add_argument("output")
    args = parser.parse_args()
    old = torch.load(args.checkpoint, map_location="cpu")["state_dict"]
    weights = {key[6:]: value for key, value in old.items() if key.startswith("model.")}
    with open(args.output, "xb") as output:
        torch.save(weights, output)


if __name__ == "__main__":
    main()

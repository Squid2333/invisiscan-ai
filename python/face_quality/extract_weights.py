"""从已校验的旧 FaceXFormer 检查点提取推理权重。"""

from argparse import ArgumentParser

import torch


def main():
    """去掉旧训练检查点的优化器和元数据，只保留模型参数。"""
    parser = ArgumentParser(description=__doc__)
    parser.add_argument("checkpoint")
    parser.add_argument("output")
    args = parser.parse_args()
    weights = torch.load(args.checkpoint, map_location="cpu")["state_dict_backbone"]
    with open(args.output, "xb") as output:
        torch.save(weights, output)


if __name__ == "__main__":
    main()

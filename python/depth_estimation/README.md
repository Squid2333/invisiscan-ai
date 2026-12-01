# VDA 推理环境

`DepthService` 的模型验证环境使用 Linux x86-64、Python 3.10 和 CUDA 12.1 wheel。用 uv 0.8.15 生成锁文件。torch、torchvision、xformers 和 einops 沿用上游版本，NumPy 1.26.4 沿用 RGBDSort 的依赖清单。OpenCV 使用同版本的无界面构建，Pillow 由 torchvision 间接安装。视频读取、导出和演示工具由各自入口管理。[VDA 上游依赖](https://github.com/DepthAnything/Video-Depth-Anything/blob/main/requirements.txt)

`weights.sha256` 记录的哈希与官方发布的 VDA Small 相对深度权重一致。 [官方权重文件](https://huggingface.co/depth-anything/Video-Depth-Anything-Small/blob/main/video_depth_anything_vits.pth)

在仓库根目录运行以下命令。最后一个参数可以换成外部挂载的权重文件路径。脚本先校验 SHA-256，再加载权重，验证 xformers CUDA 算子，并用旧版 VDA 连续处理三张经过预处理的 BGR24 合成帧。

```bash
uv run --project python/depth_estimation --locked --no-dev python python/depth_estimation/check_vda.py \
  legacy/RGBDSort/weights/video_depth_anything_vits.pth
```

没有可用 GPU 时，加 `--device cpu` 验证权重和连续帧推理。该模式使用同一份锁文件，将旧时序模块切到已有的 PyTorch attention 路径。

预处理可单独测试。以下命令验证缩放尺寸、BGR 和 RGB 像素、坐标比例及无效帧处理。

```bash
uv run --project python/depth_estimation --locked --no-dev python -m unittest discover -s python/depth_estimation -v
```

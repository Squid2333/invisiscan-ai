# VDA 推理环境

`DepthService` 的模型验证环境使用 Linux x86-64、Python 3.10 和 CUDA 12.1 wheel。用 uv 0.8.15 生成锁文件。torch、torchvision、xformers 和 einops 沿用上游版本，NumPy 1.26.4 沿用 RGBDSort 的依赖清单。OpenCV 使用同版本的无界面构建，Pillow 由 torchvision 间接安装。视频读取、导出和演示工具由各自入口管理。[VDA 上游依赖](https://github.com/DepthAnything/Video-Depth-Anything/blob/main/requirements.txt)

`weights.sha256` 记录的哈希与官方发布的 VDA Small 相对深度权重一致。 [官方权重文件](https://huggingface.co/depth-anything/Video-Depth-Anything-Small/blob/main/video_depth_anything_vits.pth)

在仓库根目录运行以下命令。最后一个参数可以换成外部挂载的权重文件路径。脚本先校验 SHA-256，再加载权重并验证 xformers CUDA 算子。随后用单独一张合成帧预热两次，连续推理三帧，再创建新会话核对第一张输出，验证重建后从空缓存开始。

```bash
uv run --project python/depth_estimation --locked --no-dev python python/depth_estimation/check_vda.py \
  legacy/RGBDSort/weights/video_depth_anything_vits.pth
```

没有可用 GPU 时，加 `--device cpu` 验证权重和连续帧推理。该模式使用同一份锁文件，时序 attention 走 VDA 已有的 PyTorch 路径。

`DepthSession` 接收 `prepare_frame` 的结果，默认模型输入尺寸为 384，返回与缩放后的图像逐像素对齐的 `float32` 相对深度图。每条流各用一个会话实例，重连或推理图尺寸变化时创建新会话并重新预热。

预处理可单独测试。以下命令验证缩放尺寸、BGR 和 RGB 像素、坐标比例及无效帧处理。

```bash
uv run --project python/depth_estimation --locked --no-dev python -m unittest discover -s python/depth_estimation -v
```

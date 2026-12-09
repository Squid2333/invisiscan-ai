# 本地开发环境

需要 Docker、Go 1.23+、Node.js/npm 和 Python 3.10。仓库根目录的 `buf.yaml`、`buf.gen.yaml` 定义 proto 检查与代码生成；本机已安装全局 Buf 时可直接运行 Make 命令，否则默认通过 `npx buf` 调用。

```sh
make proto-lint
make proto-breaking
make dev-up
make dev-replication
make test-store
make dev-pipeline
```

`dev-up` 生成 Go/Python stubs，并启动本机 PostgreSQL 与按帧号返回检测的 mock PerceptionService。PostgreSQL 首次初始化时创建 `invisiscan_a` 和 `invisiscan_cloud` 两个数据库；两边执行基础迁移，云端库额外执行 `0002_seed.sql`。首次启动后运行 `make dev-replication`，它按 `migrations/site/README.md` 配置 publication/subscription 并等待初始同步完成。开发副本角色密码固定为 `invisiscan_repl`，仅用于本机容器。连接地址只绑定到 loopback，PostgreSQL 使用 `127.0.0.1:54329`，gRPC 使用 `127.0.0.1:50051`。开发账号为 `invisiscan`，密码同名。

SQL 查询按表/领域放在 `go/internal/store/query/`，读写方法由 sqlc 生成；事务编排留在 `store`，轨迹点和图片的批量写入使用 pgx `CopyFrom`。修改查询后运行 `make sqlc-gen`。Makefile 通过 `go run` 调用固定版本 sqlc，无需全局安装。

`make dev-pipeline` 向 mock PerceptionService 以 8 FPS 发送 70 帧黑色 BGR 图，约 9 秒后退出。假图尺寸取 A 库中 `mock_camera_id` 对应的已启用相机，默认是云端 seed 复制来的相机 1。帧时间从本次回放起点按 125 毫秒递增，模拟 RTCP 帧时间。首次完整回放写入一条 `closed` 事件、两条 `ended` 轨迹和八个轨迹点。提前按 Ctrl-C 会刷盘并以 `shutdown` 结束正在进行的事件。

每个相机的回放标识默认为 `default`。重启时，同一回放标识下已经落库的事件会跳过，确认事务尚未提交的事件可以在回放时重新确认。要用同样的固定帧创建一批新的样例数据，运行 `INVISISCAN_MOCK_REPLAY_ID=demo-2 make dev-pipeline`。

启动时先尝试在 A 库取得相机的会话级 advisory lock。另一实例持有该相机时，本次启动报错退出。恢复与实时写入使用持锁的同一条连接。恢复事务按相机结束残留的 `confirmed` 轨迹、关闭 `open` 事件，结束时间取已落库的最后一帧。恢复后的 `ended` 轨迹留在数据库中等待分类。

在仓库根目录运行以下命令，检查最新一次回放。默认事件持续 875 毫秒，关闭原因为 `absence`，两条轨迹各有 5 点和 3 点。

```sh
docker compose -f deploy/dev/compose.yaml exec -T postgres psql -U invisiscan -d invisiscan_a <<'SQL'
WITH latest AS (
  SELECT * FROM events WHERE camera_id = 1 ORDER BY id DESC LIMIT 1
)
SELECT e.id, e.status, e.closed_reason, e.ended_at - e.started_at AS duration,
       t.tracker_id, t.status AS track_status, t.frame_count,
       p.seq, p.frame_time, p.bbox_x, p.bbox_y, p.bbox_w, p.bbox_h, p.depth
FROM latest e JOIN tracks t ON t.event_id = e.id
JOIN track_points p ON p.track_id = t.id
ORDER BY t.tracker_id, p.seq;
SQL
```

启动开发容器并初始化复制后，可以用独立测试相机逐帧核对落库和查询结果。

```sh
INVISISCAN_TEST_DSN='postgres://invisiscan:invisiscan@127.0.0.1:54329/invisiscan_a?sslmode=disable' \
INVISISCAN_CLOUD_TEST_DSN='postgres://invisiscan:invisiscan@127.0.0.1:54329/invisiscan_cloud?sslmode=disable' \
INVISISCAN_TEST_PERCEPTION_TARGET='127.0.0.1:50051' \
go test ./go/internal/pipeline -run '^TestMockRealtimePostgres$' -count=1 -v
```

`make test-recovery` 使用 Testcontainers 启动 PostgreSQL 和 Python mock，无需先运行 `make dev-up`。测试在确认写点、追加写点、关闭事件时终止 pipeline 子进程，随后重启两次并核对持锁范围、事务回滚、待分类轨迹和数据去重。同一命令还用两个独立 PostgreSQL 容器执行站点迁移和双向复制测试。

`make dev-down` 停止容器并保留数据库卷。容器重启会继续使用已初始化的数据库。

`go test ./go/internal/store` 默认跳过数据库测试；设置 `INVISISCAN_TEST_DSN`（A）和 `INVISISCAN_CLOUD_TEST_DSN` 可运行真实 PostgreSQL 数据层读写测试。另设置 `INVISISCAN_REPLICATION_TEST=1` 和 `INVISISCAN_A_TEST_DSN` 可运行双库写入方、奇偶 ID、`origin=none` 和断连追平测试。开发容器 DSN 分别为 `postgres://invisiscan:invisiscan@127.0.0.1:54329/invisiscan_a` 与 `postgres://invisiscan:invisiscan@127.0.0.1:54329/invisiscan_cloud`。

站点复制只在全新开发数据库、且 pipeline 尚未写入业务数据前初始化一次。持久卷已初始化后，不能重复运行 `make dev-replication`；需要清空本地开发卷后重新初始化。

## 真实 RTSP 拉流与帧时间

真实流的测量入口使用 cgo 调用 FFmpeg 解码库。在 Ubuntu 或 Debian 安装 `pkg-config`、`gcc`、`libavcodec-dev`、`libavutil-dev` 和 `libswscale-dev`，从仓库根目录执行：

```sh
INVISISCAN_RTSP_URL='rtsp://<主机 A 地址>:8554/live-raw' \
go run -tags libavcodec ./go/cmd/ingest -duration 40s -verbose
```

此命令只读流。日志记录首个 RTCP Sender Report（SR）、后续间隔、解码尺寸、输出帧数和帧时间来源。首个 SR 前的帧只用于预热解码器。SR 缺失达到 30 秒时告警，并标记 `fallback_local`。连接断开后重新拉流，跳过早于或等于上一帧时间的画面。使用隔离流测试回退时，可用 `-sr-timeout 3s` 缩短等待。

`rtcp_receive_delta_min_ms` 和 `rtcp_receive_delta_max_ms` 是拉流端收到帧末 RTP 包的本机时间减去 SR 换算时间。异机测量会混合两端时钟差、网络传输和媒体时间映射偏差；采集偏移验收需要在 A 上对照同源采集记录。

## 真实流送入感知服务

在仓库根目录启动 Python mock。下面的命令使用 uv 锁定的 Python 3.10 环境，在本机同时监听 TCP 和 Unix socket。Go 和 Python 使用 Unix socket 时需要能访问同一个套接字路径。

```sh
PYTHONPATH="$PWD/python/gen:$PWD/python" \
INVISISCAN_PERCEPTION_SOCKET='/tmp/invisiscan-perception.sock' \
uv run --project python/perception --frozen python -m perception.mock_server
```

另开终端运行拉流与感知测量。开发配置的 TCP 地址为 `127.0.0.1:50051`。使用 Unix socket 时，将目标换成 `unix:///tmp/invisiscan-perception.sock`。

```sh
INVISISCAN_RTSP_URL='rtsp://<主机 A 地址>:8554/live-raw' \
INVISISCAN_PERCEPTION_TARGET='127.0.0.1:50051' \
INVISISCAN_PERCEPTION_MAX_FPS=8 \
go run -tags libavcodec ./go/cmd/pipeline -live -duration 30s
```

`-live` 只拉流、选帧和请求感知服务。发送以本机单调时钟限速，`frame_time` 保留媒体时间。`frame_seq` 按交给调度器的帧递增，被覆盖的帧会留下跳号。结束日志记录解码、覆盖、取帧和响应数量。等式为 `decoded = overwritten + selected + pending`，其中 `pending` 为真时按 1 帧计。运行到时限时，最后一个在途请求可能尚未收到响应。

在 mock 启动命令前加 `INVISISCAN_PERCEPTION_MOCK_DELAY_MS=250` 可测慢响应。查看 `dispatch_fps`、`slot_wait_mean_ms` 和 `rpc_mean_ms`，分别表示发送帧率、从帧进入单槽到发送的平均时间，以及单次请求发出至收到响应的平均时间。

用无人工延迟的 mock 测两个端点的 16 MiB 消息上限。1440×2560 BGR24 的像素数据为 11,059,200 字节，消息上限还包含 Protobuf 元数据。

```sh
INVISISCAN_TEST_PERCEPTION_TARGET='127.0.0.1:50051' \
INVISISCAN_TEST_PERCEPTION_SOCKET='/tmp/invisiscan-perception.sock' \
go test ./go/internal/pipeline -run '^TestPythonPerceptionTransports$' -count=1 -v
```
## 两个真实感知服务

在仓库根目录运行，先执行 `make proto-gen` 更新 Go/Python 桩代码。深度和检测使用各自锁定的 Python 环境，默认在 CUDA 上运行。分别在两个终端启动。将示例权重路径换成部署时的外部挂载路径即可。

```bash
PYTHONPATH=python:python/gen uv run --project python/depth_estimation --locked --no-dev \
  python python/depth_estimation/server.py --listen unix:/tmp/invisiscan-depth.sock \
  --weights legacy/RGBDSort/weights/video_depth_anything_vits.pth
```

```bash
PYTHONPATH=python:python/gen YOLO_AUTOINSTALL=false uv run --project python/person_detection --locked --no-dev \
  python python/person_detection/server.py --listen unix:/tmp/invisiscan-detection.sock \
  --weights legacy/RGBDSort/weights/yolo26m-seg.pt
```

用 Go 拉一条 25 fps 的 RTSP 流。设置 `INVISISCAN_RTSP_URL` 覆盖示例配置的本机地址。

```bash
go run -tags libavcodec ./go/cmd/pipeline -live -config config/realtime.yaml -duration 30s
```

`depth_target` 和 `detection_target` 各自支持 Unix socket 和 TCP。使用 TCP 时，Python 的 `--listen` 和 Go 的服务地址填同一个 `127.0.0.1:端口`。用 `detection_roi: "800,1000,1200,1100"` 或环境变量 `INVISISCAN_DETECTION_ROI` 配置原图像素矩形，留空采用旧默认值，`off` 关闭 ROI。首帧用于两次 VDA 预热。检测开始后，日志里的 `handoff_bytes` 统计从深度结果转交给检测的 BGR 和 float32 深度字节。该数据经过深度到 Go、Go 到检测两段本机传输。各段 RPC 时间包含服务端计算和传输。

### 实时跟踪与写库

要在双服务模式下启用事件和轨迹写入，配置 A 侧 PostgreSQL 的 `database_url` 和已启用的 `camera_id`。例如用开发库验证时，可在两个感知服务就绪后运行：

```bash
INVISISCAN_DATABASE_URL='postgres://invisiscan:invisiscan@127.0.0.1:54329/invisiscan_a?sslmode=disable' \
  INVISISCAN_CAMERA_ID=1 INVISISCAN_BLOB_ROOT=runtime/invisiscan-blobs \
  go run -tags libavcodec ./go/cmd/pipeline -live -config config/realtime.yaml -duration 45s
```

事件按过滤后检测框数开关，轨迹按 BoT-SORT 已激活的输出计数，首次达到 3 次时写入轨迹和此前的点。人体小图从同一帧的原分辨率 BGR 裁剪，按 `tracks/{track_uuid}/body/{seq:05d}.jpg` 保存到 `blob_root`，图像键和对应轨迹点一并登记。检测或 RTSP 会话重建后，下一条有效响应开始新的跟踪状态，之前的事件和轨迹按最后输出时间收尾。

未配置 `database_url` 的双服务模式用于只测实时链路。以下命令使用独立 PostgreSQL 容器验收包含遮挡、误检和跨事件轨迹的固定序列：

```bash
INVISISCAN_TESTCONTAINERS=1 go test ./go/internal/pipeline -run '^TestRealtimeFSMPostgres$' -count=1 -v
```

### 实时重启恢复与耗时

在仓库根目录运行。按上文启动两条真实感知服务，并准备一条能持续输出人体检测的 H.264 RTSP 流。下面用 3.4 的受控多人录像复跑 3.5。录像保存在本地 `testdata/`，其 SHA-256 为 `de5e397c7fc798cdb2023736c5492a006f774bcbd401bd783a453c4f510f9b5c`。

在单独终端用 Go 依赖自带的 RTSP 示例启动一个仅本机可访问的 TCP 中继。

```bash
relay_dir=$(mktemp -d)
gortsplib_dir=$(go list -m -f '{{.Dir}}' github.com/bluenviron/gortsplib/v4)
sed -e 's/":8554"/"127.0.0.1:18554"/' -e '/^\s*UDPRT/d' -e '/^\s*Multicast/d' \
  "$gortsplib_dir/examples/server/main.go" > "$relay_dir/main.go"
go run "$relay_dir/main.go"
```

在另一终端将录像循环转码并发布。

```bash
ffmpeg -nostdin -hide_banner -loglevel error -stream_loop -1 -re \
  -i testdata/perception-replay/20261201/controlled.mp4 -map 0:v:0 -an \
  -c:v libx264 -preset ultrafast -pix_fmt yuv420p -tune zerolatency -g 25 -bf 0 \
  -f rtsp -rtsp_transport tcp rtsp://127.0.0.1:18554/controlled
```

在第三个终端执行验收。需要 Docker、`rg`、Python 3，以及 Go 构建 `libavcodec` 标签所需的 FFmpeg 开发库。若感知服务用了其他地址，可设置 `INVISISCAN_DEPTH_TARGET` 和 `INVISISCAN_DETECTION_TARGET`。

```bash
bash tools/verify_realtime_recovery.sh rtsp://127.0.0.1:18554/controlled
```

脚本新建隔离 PostgreSQL，等确认轨迹和人体图落库后向本次启动的 Go 进程发送 `SIGKILL`。它核对相机锁释放和重获、轨迹和事件恢复、其他相机数据，以及重启后 35 秒的分段耗时。日志、`recovery.txt` 和裁剪图保存在该次 `testdata/realtime-recovery/run.*` 目录。耗时记录来自 `after.log` 的「真实流感知测量结束」一行。

### 轨迹分类与人体分割

两个服务由各自的 Python 3.10 锁文件安装。分类使用 CPU；分割使用 CUDA，调试时也可传 `--device cpu`。权重来自旧链路的本地权重归档，恢复方式见 [权重说明](../../legacy/WEIGHTS.md)。在仓库根目录检查文件：

```bash
(cd legacy/RGBDSort/weights && sha256sum -c ../../../python/trajectory_classification/weights.sha256)
(cd legacy/RGBDSort/weights && sha256sum -c ../../../python/body_segmentation/weights.sha256)
```

在两个终端各运行一个服务：

```bash
PYTHONPATH=python:python/gen OMP_NUM_THREADS=1 uv run --project python/trajectory_classification --locked --no-dev \
  python python/trajectory_classification/server.py --listen unix:/tmp/invisiscan-classification.sock \
  --weights legacy/RGBDSort/weights/lstm.pth --norm legacy/RGBDSort/weights/lstm_norm.npz \
  --labels legacy/RGBDSort/weights/lstm_labels.json
```

```bash
PYTHONPATH=python:python/gen YOLO_AUTOINSTALL=false uv run --project python/body_segmentation --locked --no-dev \
  python python/body_segmentation/server.py --listen unix:/tmp/invisiscan-segmentation.sock \
  --weights legacy/RGBDSort/weights/yolo11m-seg.pt
```

按「实时跟踪与写库」配置 A 本地库和裁剪图根目录。在启动 pipeline 的终端设定 `INVISISCAN_CLASSIFICATION_TARGET=unix:///tmp/invisiscan-classification.sock` 和 `INVISISCAN_SEGMENTATION_TARGET=unix:///tmp/invisiscan-segmentation.sock`。两者配齐后才认领 `ended` 轨迹。`INVISISCAN_POST_TRACK_TIMEOUT` 默认 90 秒，租约多留 10 秒用于发布和写库。失败按 2 秒起步退避，最大间隔 1 分钟，第 5 次失败后置为 `failed`。

分割 JPEG 保存在 A 本地的 `tracks/{track_uuid}/seg/{seq:05d}.jpg`。验证同输入回归时，可把 `INVISISCAN_SEG_TEST_IMAGES` 指向 3.4 验收产生的某个 `body/` 目录：

```bash
PYTHONPATH=python:python/gen OMP_NUM_THREADS=1 uv run --project python/trajectory_classification --locked --no-dev \
  python -m unittest discover -s python/trajectory_classification -v
PYTHONPATH=python:python/gen YOLO_AUTOINSTALL=false uv run --project python/body_segmentation --locked --no-dev \
  python -m unittest discover -s python/body_segmentation -v
```

保持两条 RPC 可用并设置上面的服务地址，把 `INVISISCAN_TRACK_TEST_BODY` 指向其中一张经真实模型验证有掩码的 JPEG。下列命令使用隔离 PostgreSQL 复跑后处理，不需要启动实时检测或相机：

```bash
INVISISCAN_TESTCONTAINERS=1 go test ./go/internal/pipeline \
  -run '^TestTrackClassification(Postgres|RealServices)$' -count=1 -v
```

### 人脸对齐、质量与特征服务

权重从旧 AdaFace 项目的本地归档恢复。将 `MTCNN_WEIGHTS_DIR` 设为包含 `pnet.npy`、`rnet.npy` 和 `onet.npy` 的目录，将 `ADAFACE_CHECKPOINT_DIR` 设为包含 `adaface_ir50_ms1mv2.ckpt` 的目录。在仓库根目录检查原文件：

```bash
root=$PWD
(cd "$MTCNN_WEIGHTS_DIR" && sha256sum -c "$root/python/face_alignment_service/weights.sha256")
(cd "$ADAFACE_CHECKPOINT_DIR" && sha256sum -c "$root/python/face_embedding/weights.sha256")
```

原 AdaFace 检查点包含 PyTorch Lightning 的训练状态。在旧环境中一次性提取旧推理入口使用的模型张量，目标文件需由本次命令新建：

```bash
conda run -n DSL-FIQA python python/face_embedding/extract_weights.py \
  "$ADAFACE_CHECKPOINT_DIR/adaface_ir50_ms1mv2.ckpt" "$ADAFACE_INFERENCE_WEIGHTS"
```

分别在两个终端启动服务。两个环境都使用 Python 3.10 和 CPU 版 Torch。

```bash
PYTHONPATH=python:python/gen:legacy/AdaFace-master OMP_NUM_THREADS=2 \
  uv run --project python/face_alignment_service --locked --no-dev \
  python python/face_alignment_service/server.py --listen unix:/tmp/invisiscan-align.sock \
  --weights "$MTCNN_WEIGHTS_DIR"
```

```bash
PYTHONPATH=python:python/gen:legacy/AdaFace-master OMP_NUM_THREADS=2 \
  uv run --project python/face_embedding --locked --no-dev \
  python python/face_embedding/server.py --listen unix:/tmp/invisiscan-face-embed.sock \
  --weights "$ADAFACE_INFERENCE_WEIGHTS"
```

旧样本对照用私有临时目录。将 `OLD_FACE_JPEG_DIR` 指向至少有 20 张可提取特征旧图的目录，两条服务保持运行：

```bash
export ADAFACE_MODEL_PATH="$ADAFACE_CHECKPOINT_DIR/adaface_ir50_ms1mv2.ckpt"
ref_dir=$(mktemp -d)
PYTHONPATH=legacy/AdaFace-master ADAFACE_DEVICE=cpu OMP_NUM_THREADS=2 \
  conda run -n DSL-FIQA python python/tools/verify_face_rpc.py reference \
  --images "$OLD_FACE_JPEG_DIR" --mtcnn-weights "$MTCNN_WEIGHTS_DIR" --reference "$ref_dir/reference.json"
PYTHONPATH=python:python/gen uv run --project python/face_embedding --locked --no-dev \
  python python/tools/verify_face_rpc.py verify --images "$OLD_FACE_JPEG_DIR" \
  --reference "$ref_dir/reference.json" --alignment unix:///tmp/invisiscan-align.sock \
  --embedding unix:///tmp/invisiscan-face-embed.sock
```

验收逐张比较旧版直接提取的特征和新 JPEG RPC 链路的特征，要求余弦相似度大于 `0.995`。临时参考文件包含对齐像素和特征，保留在本机且用后清理。

质量服务使用独立的 Python 3.10、Torch 2.1.1 和 CUDA 12.1 环境。将 `FACE_QUALITY_WEIGHTS_DIR` 指向旧 DSL-FIQA 权重归档根目录，其中包含 `ckpt/custom/{DE,IQA}.pt` 和 `landmark_detection/ckpts/model.pt`。评分配置沿用仓库内的旧版 `config.conf`。检查源文件后，将 FaceXFormer 的模型张量提取到新的 `FACE_QUALITY_LANDMARK_WEIGHTS` 文件：

```bash
root=$PWD
quality_config="$root/legacy/AdaFace-master/DSLFIQA/config.conf"
(cd "$FACE_QUALITY_WEIGHTS_DIR" && sha256sum -c "$root/python/face_quality/weights.sha256")
(cd "$(dirname "$quality_config")" && sha256sum -c "$root/python/face_quality/config.sha256")
conda run -n DSL-FIQA python python/face_quality/extract_weights.py \
  "$FACE_QUALITY_WEIGHTS_DIR/landmark_detection/ckpts/model.pt" "$FACE_QUALITY_LANDMARK_WEIGHTS"
```

```bash
PYTHONPATH=python:python/gen:legacy/AdaFace-master OMP_NUM_THREADS=2 \
  uv run --project python/face_quality --locked --no-dev \
  python python/face_quality/server.py --listen unix:/tmp/invisiscan-face-quality.sock \
  --weights "$FACE_QUALITY_WEIGHTS_DIR" --landmark-weights "$FACE_QUALITY_LANDMARK_WEIGHTS" \
  --config "$quality_config"
```

质量回归向旧评分入口与新 RPC 提供同一批原始 JPEG。保持质量和特征服务运行，核对分数和排序，并将质量 RPC 返回的 `112×112` JPEG 送入 AdaFace。使用上面创建的私有参考目录：

```bash
export ADAFACE_LANDMARK_MODEL_PATH="$FACE_QUALITY_WEIGHTS_DIR/landmark_detection/ckpts/model.pt"
export DSLFIQA_DE_PATH="$FACE_QUALITY_WEIGHTS_DIR/ckpt/custom/DE.pt"
export DSLFIQA_IQA_PATH="$FACE_QUALITY_WEIGHTS_DIR/ckpt/custom/IQA.pt"
PYTHONPATH=legacy/AdaFace-master ADAFACE_DEVICE=cuda:0 OMP_NUM_THREADS=2 \
  conda run -n DSL-FIQA python python/tools/verify_face_quality_rpc.py reference \
  --images "$OLD_FACE_JPEG_DIR" --reference "$ref_dir/quality.json"
PYTHONPATH=python:python/gen uv run --project python/face_embedding --locked --no-dev \
  python python/tools/verify_face_quality_rpc.py verify \
  --images "$OLD_FACE_JPEG_DIR" --reference "$ref_dir/quality.json"
```

### 模板特征轮询与旧库迁移

主机 A 的 `INVISISCAN_DATABASE_URL` 指向本地 PostgreSQL。对象桶使用标准 AWS SDK 凭证链，凭证通过部署环境注入，`AWS_REGION` 设为桶所在区域。保持人脸对齐和特征服务运行，部署的对齐服务须支持 `lossless`。轮询和迁移都使用该选项传输无损 PNG 对齐图。以下命令独立启动每 5 秒检查新模板的进程，默认连续失败 3 次后停止重试。切换 `-model` 时应让特征端点返回对应的模型标识。

```bash
go run ./go/cmd/face-templates -bucket "$FACE_TEMPLATE_BUCKET" -s3-endpoint "$FACE_S3_ENDPOINT"
INVISISCAN_TESTCONTAINERS=1 go test ./go/internal/pipeline -run '^TestFaceTemplatesPostgres$' -count=1 -v
```

旧库迁移用只有 `SELECT` 权限的 MySQL 用户。设置 `LEGACY_MYSQL_HOST`、`LEGACY_MYSQL_USER`、`LEGACY_MYSQL_PASSWORD`，按需设 `LEGACY_MYSQL_PORT`（默认 `3306`）和 `LEGACY_MYSQL_DATABASE`（默认 `laboratory`）。确认 A 已执行 `migrations/site/a/10_id_sequences.sql`。`--after-id` 和 `--limit` 可用来分批导入。兼容端点需要在路径中携带桶名时，向迁移和轮询分别加 `--s3-path-style` 或 `-s3-path-style`。

```bash
PYTHONPATH=python/gen uv run --project python/face_migration --locked --no-dev \
  python python/tools/migrate_faces.py --bucket "$FACE_TEMPLATE_BUCKET" --s3-endpoint "$FACE_S3_ENDPOINT"
```

隔离回归需要一个新建的 `laboratory` 测试库（用 `TEST_MYSQL_ROOT_PASSWORD` 准备样本，然后以 `LEGACY_MYSQL_USER` 导入），以及已执行 `0001_init.sql`、`0003_contract_checks.sql`、A 侧 `10_id_sequences.sql` 的空 PostgreSQL。测试脚本会在本地启动模拟 S3 端点，并用对齐、特征两条真实 RPC 逐张核对 PostgreSQL 中的 20 条向量。MySQL、PostgreSQL 和参考文件均使用本机隔离数据。

```bash
AWS_ACCESS_KEY_ID=integration AWS_SECRET_ACCESS_KEY=integration AWS_DEFAULT_REGION=us-east-1 \
  PYTHONPATH=python/gen uv run --project python/face_migration --locked --no-dev \
  python python/tools/verify_face_migration.py --images "$OLD_FACE_JPEG_DIR" \
  --reference "$ref_dir/reference.json" --alignment unix:///tmp/invisiscan-align.sock \
  --embedding unix:///tmp/invisiscan-face-embed.sock
```

实际旧库的抽样验收使用独立的私有快照。在已设置旧库连接变量的终端执行抽样。从快照中选出旧版能提取特征的 20 张，再用空的隔离 PostgreSQL 核对入库向量。最后一条命令只读本机快照，使用脚本启动的模拟对象桶。快照包含原图和身份字段，使用后清理。

```bash
ref_dir=$(mktemp -d)
PYTHONPATH=python/gen uv run --project python/face_migration --locked --no-dev \
  python python/tools/snapshot_legacy_faces.py --output "$ref_dir/sample" --count 32
PYTHONPATH=legacy/AdaFace-master ADAFACE_DEVICE=cpu OMP_NUM_THREADS=2 \
  conda run -n DSL-FIQA python python/tools/verify_face_rpc.py reference \
  --images "$ref_dir/sample" --mtcnn-weights "$MTCNN_WEIGHTS_DIR" --reference "$ref_dir/reference.json"
AWS_ACCESS_KEY_ID=integration AWS_SECRET_ACCESS_KEY=integration AWS_DEFAULT_REGION=us-east-1 \
  PYTHONPATH=python/gen uv run --project python/face_migration --locked --no-dev \
  python python/tools/verify_face_migration.py --snapshot --images "$ref_dir/sample" \
  --reference "$ref_dir/reference.json" --alignment unix:///tmp/invisiscan-align.sock \
  --embedding unix:///tmp/invisiscan-face-embed.sock
```

### 室内轨迹识别

真实拉流配置启用 `face_recognition_enabled: true` 后，A 的后处理 worker 会认领有本地数据库记录的 `classified` 室内轨迹。先启动三个独立的人脸服务，填写 `face_alignment_target`、`face_embedding_target`、`face_quality_target` 和 `face_template_bucket`。对象桶沿用标准 AWS SDK 凭证链与 `AWS_REGION`，兼容对象存储可设置 `face_s3_endpoint` 和 `face_s3_path_style`。同一个 `face_model` 需要和特征服务返回的模型名、A 已准备好的模板特征一致。

默认 `match_threshold` 为 `0.35`，`enroll_threshold` 为 `0.349`，`enroll_min_quality` 为 `0.15`。首轮严格大于阈值才命中，二轮到达阈值即命中，未命中时质量达标且二轮特征有效才登记。对齐图保存在 A 本地 `tracks/{track_uuid}/face/`，陌生人注册才把第二轮的最佳图原样写入模板桶。

```bash
go run -tags libavcodec ./go/cmd/pipeline -live -config config/realtime.yaml
INVISISCAN_TESTCONTAINERS=1 go test ./go/internal/pipeline \
  -run 'TestFaceEnrollmentObjectRetry|TestFaceRecognition(Worker|Templates)Postgres' -count=1 -v
```

真实推理复测使用已经验证可评分的本机人脸 JPEG 作为分割阶段的输入，自动创建隔离 PostgreSQL 与测试对象端点。保持三个人脸服务处于运行状态，通过下列命令核对真实的质量分、登记结果和向量维度：

```bash
INVISISCAN_TESTCONTAINERS=1 \
  INVISISCAN_FACE_TEST_ALIGNMENT=unix:///tmp/invisiscan-align.sock \
  INVISISCAN_FACE_TEST_EMBEDDING=unix:///tmp/invisiscan-face-embed.sock \
  INVISISCAN_FACE_TEST_QUALITY=unix:///tmp/invisiscan-face-quality.sock \
  INVISISCAN_FACE_TEST_IMAGE="$FACE_TEST_IMAGE" \
  go test ./go/internal/pipeline -run '^TestFaceRecognitionRealServices$' -count=1 -v
```

### 轨迹后处理回放与中断测试

将已有旧轨迹目录和只读导出的 `logs` JSON 准备在本机。日志保留 `id`、`location_id`、`camera_id`、`occurred_at`、`path`、`user_id`、`picture_id` 和 `score`。按实际来源设置旧相机、站点 ID。清单中的 `seq` 是旧人体裁剪按文件名排序后的序号，旧 TXT 的点序和人体图文件分别保留。逐点时间在测试库仅用于排序。

```bash
umask 077
replay_dir=$(mktemp -d "$PWD/testdata/post-track-replay.XXXXXX")
python python/tools/inventory_post_track_replay.py --root "$OLD_TRACK_OUTPUT" --logs "$OLD_LOGS_JSON" \
  --camera-id "$OLD_CAMERA_ID" --location-id "$OLD_LOCATION_ID" --output "$replay_dir/manifest.json"
```

在本机准备同一批底库原图和 `templates.json`。每项包含相对 `file`、原文件 `sha256`、旧 `picture_id` 和字符串 `identity`。底库身份用旧用户主键或已验证的映射。旧版分类和分割用已有 YOLO 推理环境跑，旧人脸阶段用 `DSL-FIQA` 并配置上文记录的检查点环境变量。

```bash
uv run --project python/body_segmentation --locked --no-dev \
  python python/tools/reference_post_track_replay.py classify-segment --manifest "$replay_dir/manifest.json" \
  --sample "$REPLAY_SAMPLE" --output "$replay_dir/old"
ADAFACE_DEVICE=cuda:0 conda run -n DSL-FIQA python python/tools/reference_post_track_replay.py recognize \
  --manifest "$replay_dir/manifest.json" --sample "$REPLAY_SAMPLE" --output "$replay_dir/old" \
  --templates "$REPLAY_TEMPLATES" --mtcnn-weights "$MTCNN_WEIGHTS_DIR"
```

保持分类、分割和三个人脸服务运行。新版回放从 `ended` 轨迹开始，通过现有后处理和五条真实 RPC 执行，报告包括原始回包和数据库终态。隔离库和模拟 S3 由测试启动。

```bash
INVISISCAN_TESTCONTAINERS=1 \
  INVISISCAN_REPLAY_MANIFEST="$replay_dir/manifest.json" INVISISCAN_REPLAY_SAMPLE="$REPLAY_SAMPLE" \
  INVISISCAN_REPLAY_TEMPLATES="$REPLAY_TEMPLATES" INVISISCAN_REPLAY_OUTPUT="$replay_dir/current.json" \
  INVISISCAN_REPLAY_CLASSIFICATION=unix:///tmp/invisiscan-classification.sock \
  INVISISCAN_REPLAY_SEGMENTATION=unix:///tmp/invisiscan-segmentation.sock \
  INVISISCAN_REPLAY_ALIGNMENT=unix:///tmp/invisiscan-align.sock \
  INVISISCAN_REPLAY_EMBEDDING=unix:///tmp/invisiscan-face-embed.sock \
  INVISISCAN_REPLAY_QUALITY=unix:///tmp/invisiscan-face-quality.sock \
  go test ./go/internal/pipeline -run '^TestPostTrackArchiveReplay$' -count=1 -v
python python/tools/compare_post_track_replay.py --legacy "$replay_dir/old" --current "$replay_dir/current.json" \
  --report "$replay_dir/comparison.json"
INVISISCAN_TESTCONTAINERS=1 go test ./go/internal/pipeline \
  -run '^Test(PostTrackCommitRestart|PostTrackReplayRecognitionBranches|FaceRecognitionWorkerPostgres)$' -count=1 -v
```

回放目录须留在 Git 忽略范围内。真人流补测应留同一段原始录像，保证两侧解码帧一致。检测到完整进出片段后，可用下节 `tools/replay_perception.py` 先核对两侧通过深度门限的帧，再选择可用于后处理的轨迹。

## 同帧回归

在仓库根目录使用旧 `videoDepthAnything` Conda 环境。回放工具在同一套库版本下运行旧参考入口和新 gRPC 处理代码，避免把库版本变化混入算法对照。现场服务的独立环境仍由各自的锁文件定义。

```bash
conda run -n videoDepthAnything python -m pip install --target /tmp/invisiscan-replay-grpc \
  grpcio==1.74.0 protobuf==6.31.1
PYTHONPATH=/tmp/invisiscan-replay-grpc YOLO_AUTOINSTALL=false \
  conda run -n videoDepthAnything python tools/replay_perception.py \
  testdata/perception-replay/20261201/camera.mp4 testdata/perception-replay/camera-check \
  --frames 32 --fps 8 --reset-at 17 --invalidate-roi-at 7 8 --deterministic
```

工具只解码一次录像，再将相同的 BGR 字节按固定节拍送入两边。`seq` 是从 1 起的回放帧号，`source_index` 是从 0 起的原录像帧号。每次重置使用同一张帧预热两次，重置帧只预热。`--invalidate-roi-at` 在指定推理帧将送入过滤的 ROI 深度置为无效，原始 VDA 深度仍参与对比。可指定设备、采样帧率、ROI、随机种子和重置点。

输出目录必须是新目录。先读 `summary.json` 的第一处差异与各阶段误差，再按帧号查 `legacy.jsonl`、`current.jsonl` 和 `differences.jsonl`。报告记录录像和权重哈希、库版本和容差。默认写入结构化数据及图像摘要，`--save-arrays` 可额外保存 BGR、深度和掩码数组。样本与报告放在 Git 忽略的 `testdata/`。

默认保留旧入口和新服务各自的运行参数，用于识别上线参数下的差异。加 `--deterministic` 使用相同的确定性 GPU 算子，并关闭两边的 cuDNN benchmark 和 TF32，以检查算法等价。任一帧超容差时仍写完报告，命令退出码为 1。

## BoT-SORT 黄金数据

用开发机现有的 `videoDepthAnything` 环境作底座，将旧版 Ultralytics 和数值依赖装到临时目录。以下命令从仓库根目录执行，输出目录需是新目录。

```bash
conda run -n videoDepthAnything python -m pip install --no-deps \
  --target /tmp/invisiscan-tracker-83229 ultralytics==8.3.229 numpy==1.26.4 lap==0.5.12
export PYTHONPATH=/tmp/invisiscan-tracker-83229 CUDA_VISIBLE_DEVICES='' YOLO_AUTOINSTALL=false
replay=testdata/perception-replay/20261201
golden=testdata/tracker-golden/rebuild
conda run -n videoDepthAnything python tools/record_tracker_golden.py record "$golden" \
  --perception "camera=$replay/camera-deterministic" \
  --perception "controlled=$replay/controlled-fixed"
conda run -n videoDepthAnything python tools/record_tracker_golden.py verify "$golden"
```

工具默认生成两段人工序列。可用 `--perception 名称=报告目录` 加入 2.5 的旧侧 `legacy.jsonl`。现有 YOLO26 权重包含旧版不支持的 `Segment26`，所以录像样本使用 2.5 在 Ultralytics 8.4.37 下录好的检测框、ReID 和 GMC。黄金输出由 Ultralytics 8.3.229 的原版 `BOTSORT.update` 生成，录制和回放均可在 CPU 上执行。

每个 JSONL 文件对应一段序列。每行的 `input` 是一次跟踪更新，`expected` 是旧版输出与状态。过滤后框仍按原顺序保存，低于 0.1 的框没有 ReID 向量。二维仿射按上一帧到当前帧记录。录像的预热帧不调用跟踪器，下一次更新的 `reset` 表示重新编号。输出 `rows` 保留旧版行序与列序，最后一列索引对应当帧高分框的局部顺序。`tracked` 写入活动和未激活的轨迹，`lost_ids` 记录当前丢失列表，`removed_ids` 记录旧跟踪器截至当帧的累计移除集合。

`manifest.json` 记录依赖、跟踪参数、源数据及权重摘要、每段 JSONL 摘要和覆盖统计。本轮样本保存在 `testdata/tracker-golden/20261203/`。

## Go 跟踪逐帧回放

在仓库根目录运行，回放只读取黄金清单和 JSONL。

```bash
golden=testdata/tracker-golden/20261203
go run ./go/cmd/track-replay -golden "$golden"
CGO_ENABLED=0 go test ./go/internal/track -run '^TestReplayGolden$' -count=1 -v
```

第一条命令校验样本 SHA256，逐帧比较输出顺序、ID、检测索引、激活状态、丢失及移除集合。框坐标按每一维绝对误差 `1e-3` 像素验收。报告每段的帧数、已比较的帧数和最大框坐标误差。出现分叉时，该段停在第一处差异，报告 `seq`、字段、双方当帧输出，以及 Go 的两轮关联。运行编译后的命令时，退出码 0 表示通过，1 表示结果有差异，2 表示输入或执行出错。

要看旧版同帧的代价矩阵，在上一节配置的旧版环境中执行下面的命令。将 `crossing-reid` 和 `3` 替换成 Go 报告的样本名和 `seq`。

```bash
conda run -n videoDepthAnything python tools/record_tracker_golden.py trace "$golden" crossing-reid 3
```

先按 `stage` 找到同一轮，再用 `track_ids`、`detection_indices` 对齐矩阵行列，核对门限、代价和匹配。列使用当帧高分框的局部索引。`matches` 使用从零起算的矩阵行列索引。若怀疑是等代价分配，需保留首处分叉的两份矩阵并证明两种分配均合法且总代价相同，再单独登记；命令会报出该差异。

GitHub Actions 运行第二条命令对应的同一套跟踪测试，使用仓库内两段共 24 帧的人工序列。完整的 84 帧与录像继续保存在本地。

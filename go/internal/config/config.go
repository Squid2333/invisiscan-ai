package config

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/env"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
)

// Config 是全程序的配置。它有“两套用法”：
//   - mock 回放：要数据库地址，要跟踪阈值、回放 ID 这些；
//   - 真实拉流：要 rtsp_url 和限帧参数。配置数据库时，双服务路径同时写入事件和轨迹。
//
// 两条路要的字段不一样，所以入口分成 Load 和 LoadLive，校验也各管一摊。
type Config struct {
	InstanceID       string        `koanf:"instance_id"`
	DatabaseURL      string        `koanf:"database_url"`
	CameraID         int64         `koanf:"camera_id"` // 实时写库使用的相机 ID。
	BlobRoot         string        `koanf:"blob_root"` // 本地人体裁剪图的存储根目录。
	RTSPURL          string        `koanf:"rtsp_url"`
	PerceptionTarget string        `koanf:"perception_target"`
	DepthTarget      string        `koanf:"depth_target"`
	DetectionTarget  string        `koanf:"detection_target"`
	DetectionROI     string        `koanf:"detection_roi"` // 原图像素 x1,y1,x2,y2，off 关闭。
	PerceptionMaxFPS int           `koanf:"perception_max_fps"`
	MaxMessageBytes  int           `koanf:"max_message_bytes"`
	StartupTimeout   time.Duration `koanf:"startup_timeout"`
	InferenceTimeout time.Duration `koanf:"inference_timeout"`
	MockCameraID     int64         `koanf:"mock_camera_id"`
	MockReplayID     string        `koanf:"mock_replay_id"`
	MinTrackFrames   int32         `koanf:"min_track_frames"`
	MaxAbsentFrames  int           `koanf:"max_absent_frames"`
	DepthEMAAlpha    float64       `koanf:"depth_ema_alpha"`

	ClassificationTarget string        `koanf:"classification_target"`
	SegmentationTarget   string        `koanf:"segmentation_target"`
	PostTrackTimeout     time.Duration `koanf:"post_track_timeout"`

	FaceRecognitionEnabled bool    `koanf:"face_recognition_enabled"`
	FaceAlignmentTarget    string  `koanf:"face_alignment_target"`
	FaceEmbeddingTarget    string  `koanf:"face_embedding_target"`
	FaceQualityTarget      string  `koanf:"face_quality_target"`
	FaceModel              string  `koanf:"face_model"`
	MatchThreshold         float32 `koanf:"match_threshold"`
	EnrollThreshold        float32 `koanf:"enroll_threshold"`
	EnrollMinQuality       float32 `koanf:"enroll_min_quality"`
	FaceTemplateBucket     string  `koanf:"face_template_bucket"`
	FaceS3Endpoint         string  `koanf:"face_s3_endpoint"`
	FaceS3PathStyle        bool    `koanf:"face_s3_path_style"`
}

// Load 读 mock 回放要用的配置：通用字段之外，还要求数据库和跟踪参数齐全。
func Load(path string) (Config, error) {
	cfg, err := load(path)
	if err != nil {
		return Config{}, err
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// LoadLive 读真实拉流配置，只有启用写库时才校验数据库和状态机参数：
//   - rtsp_url 必须是 rtsp:// 或 rtsps:// 且带主机名，不然连不上；
//   - perception_max_fps 必须能换算出正的帧间隔，否则定时器会变成 0 间隔空转。
func LoadLive(path string) (Config, error) {
	cfg, err := load(path)
	if err != nil {
		return Config{}, err
	}
	parsed, err := url.Parse(cfg.RTSPURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "rtsp" && parsed.Scheme != "rtsps") {
		return Config{}, fmt.Errorf("rtsp_url must be an RTSP URL")
	}
	if err := cfg.validatePerception(); err != nil {
		return Config{}, err
	}
	if (cfg.DepthTarget == "") != (cfg.DetectionTarget == "") {
		return Config{}, fmt.Errorf("depth_target and detection_target must be set together")
	}
	if cfg.DepthTarget == "" && cfg.PerceptionTarget == "" {
		return Config{}, fmt.Errorf("perception_target or both realtime targets are required")
	}
	if cfg.DepthTarget != "" && cfg.InferenceTimeout <= 0 {
		return Config{}, fmt.Errorf("inference_timeout must be positive")
	}
	if cfg.ClassificationTarget != "" && cfg.SegmentationTarget != "" && cfg.PostTrackTimeout <= 0 {
		return Config{}, fmt.Errorf("post_track_timeout must be positive")
	}
	if cfg.PerceptionMaxFPS <= 0 || cfg.PerceptionMaxFPS > int(time.Second) {
		return Config{}, fmt.Errorf("perception_max_fps must permit a positive frame interval")
	}
	if cfg.DatabaseURL != "" {
		if cfg.DepthTarget == "" || cfg.CameraID <= 0 || strings.TrimSpace(cfg.BlobRoot) == "" {
			return Config{}, fmt.Errorf("live persistence requires both realtime targets, a positive camera_id and blob_root")
		}
		if err := cfg.validatePersistence(); err != nil {
			return Config{}, err
		}
	}
	if cfg.FaceRecognitionEnabled {
		if err := cfg.validateFaceRecognition(); err != nil {
			return Config{}, err
		}
	}
	return cfg, nil
}

// validateFaceRecognition 在注册室内处理器前检查推理和模板桶配置。
func (c Config) validateFaceRecognition() error {
	if c.DatabaseURL == "" || c.PostTrackTimeout <= 0 {
		return fmt.Errorf("启用人脸识别需要本地数据库和正数 post_track_timeout")
	}
	if strings.TrimSpace(c.FaceAlignmentTarget) == "" || strings.TrimSpace(c.FaceEmbeddingTarget) == "" ||
		strings.TrimSpace(c.FaceQualityTarget) == "" || strings.TrimSpace(c.FaceModel) == "" || strings.TrimSpace(c.FaceTemplateBucket) == "" {
		return fmt.Errorf("启用人脸识别需要三个 RPC 端点、模型名和模板桶")
	}
	if !(0 <= c.EnrollThreshold && c.EnrollThreshold <= c.MatchThreshold && c.MatchThreshold <= 1 &&
		0 <= c.EnrollMinQuality && c.EnrollMinQuality <= 1) {
		return fmt.Errorf("人脸识别阈值必须在 0 到 1 之间，二轮阈值不得高于首轮阈值")
	}
	if c.FaceS3Endpoint != "" {
		endpoint, err := url.Parse(c.FaceS3Endpoint)
		if err != nil || endpoint.Host == "" || endpoint.User != nil || (endpoint.Scheme != "https" && endpoint.Scheme != "http") {
			return fmt.Errorf("face_s3_endpoint 必须是 HTTP 或 HTTPS 地址")
		}
	}
	return nil
}

// load 只干“合并”这一件事：默认值 ← 配置文件 ← INVISISCAN_ 开头的环境变量，
// 合完直接返回，不校验。单独拆出来是因为两个入口都从这一步开始，区别只在后面的检查。
func load(path string) (Config, error) {
	k := koanf.New(".")
	if path != "" {
		if _, err := os.Stat(path); err == nil {
			if err := k.Load(file.Provider(path), yaml.Parser()); err != nil {
				return Config{}, fmt.Errorf("load config file: %w", err)
			}
		} else if !os.IsNotExist(err) {
			return Config{}, fmt.Errorf("stat config file: %w", err)
		}
	}

	if err := k.Load(env.Provider("INVISISCAN_", ".", func(key string) string {
		return strings.ToLower(strings.TrimPrefix(key, "INVISISCAN_"))
	}), nil); err != nil {
		return Config{}, fmt.Errorf("load environment: %w", err)
	}

	// 帧数取自 legacy/RGBDSort/sort.py。深度平滑系数取自
	// legacy/RGBDSort/RGBsort.py 的 update_track_depth_cache。
	cfg := Config{
		PerceptionMaxFPS: 8, InferenceTimeout: 30 * time.Second, CameraID: 1, BlobRoot: "runtime/invisiscan-blobs",
		PostTrackTimeout: 90 * time.Second,
		// 两轮相似度与最低登记质量沿用旧 AdaFace redis_comsumer.py 和 utils.py。
		FaceModel: "adaface_ir50_ms1mv2", MatchThreshold: .35, EnrollThreshold: .349, EnrollMinQuality: .15,
		MockCameraID: 1, MockReplayID: "default", MinTrackFrames: 3, MaxAbsentFrames: 20, DepthEMAAlpha: 0.8,
	}
	if err := k.Unmarshal("", &cfg); err != nil {
		return Config{}, fmt.Errorf("decode config: %w", err)
	}
	return cfg, nil
}

// Validate 是 mock 路径的完整校验：感知那几项交给 validatePerception，
// 剩下的数据库地址、相机/跟踪参数、回放 ID、深度平滑系数都在这。
func (c Config) Validate() error {
	if err := c.validatePerception(); err != nil {
		return err
	}
	if c.PerceptionTarget == "" {
		return fmt.Errorf("perception_target is required")
	}
	if c.MockCameraID <= 0 {
		return fmt.Errorf("mock_camera_id must be positive")
	}
	if strings.TrimSpace(c.MockReplayID) == "" {
		return fmt.Errorf("mock_replay_id must not be empty")
	}
	return c.validatePersistence()
}

// validatePersistence 校验 mock 和实时 FSM 共用的数据库及状态机参数。
func (c Config) validatePersistence() error {
	parsed, err := url.Parse(c.DatabaseURL)
	if err != nil || parsed.Scheme != "postgres" && parsed.Scheme != "postgresql" || parsed.Host == "" {
		return fmt.Errorf("database_url must be a PostgreSQL URL")
	}
	if c.MinTrackFrames <= 0 || c.MaxAbsentFrames <= 0 {
		return fmt.Errorf("min_track_frames and max_absent_frames must be positive")
	}
	if !(c.DepthEMAAlpha >= 0 && c.DepthEMAAlpha <= 1) {
		return fmt.Errorf("depth_ema_alpha must be between 0 and 1")
	}
	return nil
}

// validatePerception 是两条路径共用的那部分校验：实例名、
// 单条消息上限、建流超时。抽出来是为了 mock 和 live 用同一套标准，不会各写一份。
func (c Config) validatePerception() error {
	if c.InstanceID == "" {
		return fmt.Errorf("instance_id is required")
	}
	if c.MaxMessageBytes < 1<<20 {
		return fmt.Errorf("max_message_bytes must be at least 1048576")
	}
	if c.StartupTimeout <= 0 {
		return fmt.Errorf("startup_timeout must be positive")
	}
	return nil
}

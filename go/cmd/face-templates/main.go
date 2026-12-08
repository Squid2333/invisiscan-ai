// face-templates 在主机 A 上独立运行，模板补算不需要启动摄像头链路。
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	pb "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/blob"
	"github.com/Squid2333/invisiscan-ai/go/internal/pipeline"
	"github.com/Squid2333/invisiscan-ai/go/internal/store/db"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/jackc/pgx/v5/pgxpool"
)

// main 读取部署参数，数据库和 AWS 凭证从环境加载。
func main() {
	align := flag.String("alignment", "unix:///tmp/invisiscan-align.sock", "人脸对齐服务地址")
	embed := flag.String("embedding", "unix:///tmp/invisiscan-face-embed.sock", "人脸特征服务地址")
	model := flag.String("model", "adaface_ir50_ms1mv2", "只计算这个模型的模板特征")
	bucket := flag.String("bucket", "", "存放模板原图的对象存储桶")
	endpoint := flag.String("s3-endpoint", "", "S3 兼容地址，留空使用 AWS 默认地址")
	pathStyle := flag.Bool("s3-path-style", false, "在 URL 路径中传递桶名")
	attempts := flag.Int("attempts", 3, "模板失败达到此次数后停止重试")
	timeout := flag.Duration("timeout", 30*time.Second, "单张模板从下载到提特征的时限")
	limit := flag.Int("max-message-bytes", 16<<20, "单条 RPC 消息大小上限")
	flag.Parse()

	dsn := os.Getenv("INVISISCAN_DATABASE_URL")
	if dsn == "" || strings.TrimSpace(*model) == "" || *bucket == "" || *align == "" || *embed == "" ||
		*attempts <= 0 || *attempts > math.MaxInt32 || *timeout <= 0 || *limit <= 0 {
		fmt.Fprintln(os.Stderr, "请配置 INVISISCAN_DATABASE_URL、对象桶、模型和 RPC 地址，并使用有效的超时与次数")
		os.Exit(2)
	}
	if *endpoint != "" {
		u, err := url.Parse(*endpoint)
		if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
			fmt.Fprintln(os.Stderr, "S3 endpoint 必须是 HTTP 或 HTTPS 地址")
			os.Exit(2)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	worker := pipeline.FaceTemplateWorker{Model: *model, MaxAttempts: int32(*attempts), MaxBytes: *limit, Timeout: *timeout}
	if err := run(ctx, worker, dsn, *align, *embed, *bucket, *endpoint, *pathStyle, logger); err != nil {
		logger.Error("模板特征进程停止", "error", err)
		os.Exit(1)
	}
}

// run 绑定主机 A 的数据库、对象桶和两个推理端点，随后开启轮询。
func run(ctx context.Context, worker pipeline.FaceTemplateWorker, dsn, align, embed, bucket, endpoint string,
	pathStyle bool, logger *slog.Logger) error {
	startup, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	pool, err := pgxpool.New(startup, dsn)
	if err != nil {
		return fmt.Errorf("读取主机 A 的数据库配置: %w", err)
	}
	defer pool.Close()
	if err := pool.Ping(startup); err != nil {
		return fmt.Errorf("连接主机 A 数据库: %w", err)
	}
	awsConfig, err := awsconfig.LoadDefaultConfig(startup, awsconfig.WithRetryMaxAttempts(1))
	if err != nil {
		return fmt.Errorf("载入对象存储凭证配置: %w", err)
	}
	if awsConfig.Region == "" {
		return fmt.Errorf("请设置对象存储的 AWS_REGION")
	}
	client := s3.NewFromConfig(awsConfig, func(options *s3.Options) {
		if endpoint != "" {
			options.BaseEndpoint = aws.String(endpoint)
		}
		options.UsePathStyle = pathStyle
	})
	alignConn, err := pipeline.NewPerceptionConnection(align, worker.MaxBytes)
	if err != nil {
		return fmt.Errorf("创建对齐服务连接: %w", err)
	}
	defer alignConn.Close()
	embedConn, err := pipeline.NewPerceptionConnection(embed, worker.MaxBytes)
	if err != nil {
		return fmt.Errorf("创建特征服务连接: %w", err)
	}
	defer embedConn.Close()
	worker.Queries = db.New(pool)
	worker.Objects = blob.S3{Client: client, Bucket: bucket}
	worker.Alignment = pb.NewFaceAlignmentServiceClient(alignConn)
	worker.Embedding = pb.NewFaceEmbeddingServiceClient(embedConn)
	logger.Info("开始轮询人脸模板", "model", worker.Model)
	worker.Run(ctx, logger)
	return nil
}

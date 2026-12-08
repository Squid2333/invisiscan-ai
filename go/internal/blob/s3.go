// Package blob 通过对象键读取模板原图，数据库无需保存存储地址或凭证。
package blob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

type S3 struct {
	Client *s3.Client
	Bucket string
}

// OpenS3 统一使用主机 A 的凭证和 S3 兼容端点，重试由业务任务控制。
func OpenS3(ctx context.Context, bucket, endpoint string, pathStyle bool) (S3, error) {
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRetryMaxAttempts(1))
	if err != nil {
		return S3{}, fmt.Errorf("载入对象存储配置: %w", err)
	}
	if cfg.Region == "" {
		return S3{}, fmt.Errorf("请设置对象存储的 AWS_REGION")
	}
	client := s3.NewFromConfig(cfg, func(options *s3.Options) {
		if endpoint != "" {
			options.BaseEndpoint = aws.String(endpoint)
		}
		options.UsePathStyle = pathStyle
	})
	return S3{Client: client, Bucket: bucket}, nil
}

// Read 把原图读入推理请求，限制下载量以免大对象超过 RPC 上限。
func (s S3) Read(ctx context.Context, key string, limit int64) ([]byte, error) {
	object, err := s.Client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(key)})
	if err != nil {
		return nil, fmt.Errorf("读取对象 %q: %w", key, err)
	}
	defer object.Body.Close()
	data, err := io.ReadAll(io.LimitReader(object.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("下载对象 %q: %w", key, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("对象 %q 超过消息大小上限", key)
	}
	return data, nil
}

// PutJPEGOnce 先条件写入，复跑时核对旧对象字节，保护已保存的原图。
func (s S3) PutJPEGOnce(ctx context.Context, key string, data []byte) error {
	_, err := s.Client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s.Bucket), Key: aws.String(key), Body: bytes.NewReader(data),
		ContentType: aws.String("image/jpeg"), IfNoneMatch: aws.String("*"),
	})
	if err == nil {
		return nil
	}
	var response *smithyhttp.ResponseError
	if !errors.As(err, &response) || response.HTTPStatusCode() != 412 {
		return fmt.Errorf("写入模板原图 %q: %w", key, err)
	}
	existing, err := s.Read(ctx, key, int64(len(data)))
	if err != nil {
		return err
	}
	if !bytes.Equal(data, existing) {
		return fmt.Errorf("模板对象 %q 已存在不同内容", key)
	}
	return nil
}

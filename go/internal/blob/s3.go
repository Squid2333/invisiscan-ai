// Package blob 通过对象键读取模板原图，数据库无需保存存储地址或凭证。
package blob

import (
	"context"
	"fmt"
	"io"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type S3 struct {
	Client *s3.Client
	Bucket string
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

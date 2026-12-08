package pipeline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/jpeg"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/Squid2333/invisiscan-ai/go/internal/store"
)

// stagedTrackImages 先暂存推理结果，持有效租约时才把新图片发布到稳定键。
type stagedTrackImages struct {
	root, temp string
	images     []store.TrackImage
	staged     []store.TrackImage
}

// sameJPEGSize 检查回包或本地复用文件的格式和尺寸。
func sameJPEGSize(data []byte, width, height int) bool {
	decoded, err := jpeg.Decode(bytes.NewReader(data))
	return err == nil && decoded.Bounds().Dx() == width && decoded.Bounds().Dy() == height
}

// reuse 进程可能在发布图片后、登记前退出，同尺寸的已发布图可以重新登记。
func (o *stagedTrackImages) reuse(image store.TrackImage, width, height int) (bool, error) {
	data, err := o.reuseJPEG(image, width, height)
	return data != nil, err
}

// reuseJPEG 返回已发布的像素，让重试使用与稳定键相同的图像做推理。
func (o *stagedTrackImages) reuseJPEG(image store.TrackImage, width, height int) ([]byte, error) {
	data, err := os.ReadFile(filepath.Join(o.root, filepath.FromSlash(image.ObjectKey)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取已发布的轨迹图 %s: %w", image.ObjectKey, err)
	}
	if !sameJPEGSize(data, width, height) {
		return nil, fmt.Errorf("已发布的轨迹图 %s 无效或尺寸不符", image.ObjectKey)
	}
	o.images = append(o.images, image)
	return data, nil
}

// stage 一次请求只在内存中保留当前批次，已完成的 JPEG 暂存到相同文件系统。
func (o *stagedTrackImages) stage(image store.TrackImage, data []byte) error {
	if o.temp == "" {
		dir, err := os.MkdirTemp(o.root, ".track-images-")
		if err != nil {
			return fmt.Errorf("创建轨迹图暂存目录: %w", err)
		}
		o.temp = dir
	}
	file, err := os.OpenFile(filepath.Join(o.temp, filepath.Base(image.ObjectKey)), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("暂存轨迹图 %s: %w", image.ObjectKey, err)
	}
	_, writeErr := file.Write(data)
	err = errors.Join(writeErr, file.Sync(), file.Close())
	if err != nil {
		return fmt.Errorf("写入暂存轨迹图 %s: %w", image.ObjectKey, err)
	}
	o.images = append(o.images, image)
	o.staged = append(o.staged, image)
	return nil
}

// persist 原子发布完整文件后，使用阶段事务登记图像。
func (o *stagedTrackImages) persist(ctx context.Context, tx *store.Store, id int64) error {
	for _, image := range o.staged {
		if err := ctx.Err(); err != nil {
			return err
		}
		label := "对齐图"
		if image.Kind == "seg" {
			label = "分割图"
		}
		target := filepath.Join(o.root, filepath.FromSlash(image.ObjectKey))
		if err := os.MkdirAll(filepath.Dir(target), 0750); err != nil {
			return fmt.Errorf("创建%s目录: %w", label, err)
		}
		if err := os.Link(filepath.Join(o.temp, filepath.Base(target)), target); err != nil {
			return fmt.Errorf("发布%s %s: %w", label, image.ObjectKey, err)
		}
	}
	return tx.InsertTrackImages(ctx, id, o.images)
}

// cleanup 只清理本次任务创建的暂存目录，已发布的图片保留给重试。
func (o *stagedTrackImages) cleanup() {
	if o.temp != "" {
		_ = os.RemoveAll(o.temp)
	}
}

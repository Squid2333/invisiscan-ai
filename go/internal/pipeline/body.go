package pipeline

import (
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"sync"

	pb "github.com/Squid2333/invisiscan-ai/gen/go/invisiscan/v1"
	"github.com/Squid2333/invisiscan-ai/go/internal/store"
)

// bodyCrop 持有裁剪后的小图，不占用调度器的整帧缓冲。
type bodyCrop struct {
	seq    int32
	pixels *image.NRGBA
}

type bodyReceipt struct {
	image store.TrackImage
	done  <-chan error
}

type bodyJob struct {
	key    string
	pixels *image.NRGBA
	done   chan<- error
}

// bodyWriter 在后台编码 JPEG。队列有界，磁盘跟不上时让调度器继续只保留最新帧。
type bodyWriter struct {
	jobs chan bodyJob
	wait sync.WaitGroup
}

// newBodyWriter 创建本地写图队列，数据库连接始终由 FSM 所在的 goroutine 使用。
func newBodyWriter(root string) *bodyWriter {
	writer := &bodyWriter{jobs: make(chan bodyJob, 32)}
	for range 2 {
		writer.wait.Add(1)
		go func() {
			defer writer.wait.Done()
			for job := range writer.jobs {
				job.done <- writeBody(root, job)
			}
		}()
	}
	return writer
}

// close 停止接收新图，并等已入队的写图工作结束。
func (w *bodyWriter) close() {
	close(w.jobs)
	w.wait.Wait()
}

// enqueue 用轨迹 UUID 和点序号确定对象键，落库前通过回执确认文件已写好。
func (w *bodyWriter) enqueue(ctx context.Context, trackUUID string, crop bodyCrop) (bodyReceipt, error) {
	key := fmt.Sprintf("tracks/%s/body/%05d.jpg", trackUUID, crop.seq)
	done := make(chan error, 1)
	select {
	case w.jobs <- bodyJob{key: key, pixels: crop.pixels, done: done}:
		return bodyReceipt{image: store.TrackImage{Kind: "body", Seq: crop.seq, ObjectKey: key}, done: done}, nil
	case <-ctx.Done():
		return bodyReceipt{}, ctx.Err()
	}
}

// awaitBodies 只把已经成功写出的图交给事务登记。
func awaitBodies(ctx context.Context, receipts []bodyReceipt) ([]store.TrackImage, error) {
	images := make([]store.TrackImage, 0, len(receipts))
	for _, receipt := range receipts {
		select {
		case err := <-receipt.done:
			if err != nil {
				return nil, fmt.Errorf("写人体裁剪 %s: %w", receipt.image.ObjectKey, err)
			}
			images = append(images, receipt.image)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return images, nil
}

// cropBody 按旧版边界裁剪已旋转的原分辨率 BGR 帧，再将小图转成 JPEG 编码所需的 RGB。
func cropBody(src *pb.Image, point store.Point) *image.NRGBA {
	width, height := int(src.Width), int(src.Height)
	x1 := min(max(int(point.BBoxX), 0), width-1)
	y1 := min(max(int(point.BBoxY), 0), height-1)
	x2 := min(max(int(point.BBoxX)+int(point.BBoxW), 0), width)
	y2 := min(max(int(point.BBoxY)+int(point.BBoxH), 0), height)
	if x2 <= x1 || y2 <= y1 {
		return nil
	}
	crop := image.NewNRGBA(image.Rect(0, 0, x2-x1, y2-y1))
	for y := range y2 - y1 {
		s, d := ((y+y1)*width+x1)*3, y*crop.Stride
		for range x2 - x1 {
			crop.Pix[d], crop.Pix[d+1], crop.Pix[d+2], crop.Pix[d+3] = src.Data[s+2], src.Data[s+1], src.Data[s], 255
			s += 3
			d += 4
		}
	}
	return crop
}

// writeBody 先在同一目录写完整的 JPEG，再一次性发布到最终键，避免覆盖同名原图。
func writeBody(root string, job bodyJob) error {
	path := filepath.Join(root, filepath.FromSlash(job.key))
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".body-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if err := jpeg.Encode(file, job.pixels, &jpeg.Options{Quality: 95}); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	return os.Link(file.Name(), path)
}

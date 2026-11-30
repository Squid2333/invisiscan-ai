//go:build libavcodec && cgo

package ingest

/*
#cgo pkg-config: libavcodec libavutil libswscale
#include <errno.h>
#include <libavcodec/avcodec.h>
#include <libavutil/imgutils.h>
#include <libswscale/swscale.h>

static int no_frame(int status) {
	return status == AVERROR(EAGAIN);
}

static int copy_bgr(struct SwsContext **scale, const AVFrame *src, AVFrame *dst,
	uint8_t *packed, int packed_size) {
	enum AVPixelFormat format = src->format;
	int full_range = src->color_range == AVCOL_RANGE_JPEG;
	// YUVJ 与对应 YUV 的内存布局相同，区别在于色阶范围。
	switch (format) {
	case AV_PIX_FMT_YUVJ420P: format = AV_PIX_FMT_YUV420P; full_range = 1; break;
	case AV_PIX_FMT_YUVJ422P: format = AV_PIX_FMT_YUV422P; full_range = 1; break;
	case AV_PIX_FMT_YUVJ444P: format = AV_PIX_FMT_YUV444P; full_range = 1; break;
	case AV_PIX_FMT_YUVJ440P: format = AV_PIX_FMT_YUV440P; full_range = 1; break;
	case AV_PIX_FMT_YUVJ411P: format = AV_PIX_FMT_YUV411P; full_range = 1; break;
	default: break;
	}
	if (dst->width != src->width || dst->height != src->height || !dst->data[0]) {
		av_frame_unref(dst);
		dst->width = src->width;
		dst->height = src->height;
		dst->format = AV_PIX_FMT_BGR24;
		int status = av_frame_get_buffer(dst, 32);
		if (status < 0) {
			return status;
		}
	}
	*scale = sws_getCachedContext(*scale, src->width, src->height, format,
		dst->width, dst->height, dst->format, SWS_BILINEAR, NULL, NULL, NULL);
	if (!*scale) {
		return AVERROR(ENOMEM);
	}
	const int *coefficients = sws_getCoefficients(src->colorspace);
	int status = sws_setColorspaceDetails(*scale, coefficients, full_range,
		coefficients, 1, 0, 1 << 16, 1 << 16);
	if (status < 0) {
		return status;
	}
	status = sws_scale(*scale, (const uint8_t *const *)src->data, src->linesize,
		0, src->height, dst->data, dst->linesize);
	if (status < 0) {
		return status;
	}
	return av_image_copy_to_buffer(packed, packed_size, (const uint8_t *const *)dst->data,
		dst->linesize, dst->format, dst->width, dst->height, 1);
}
*/
import "C"

// 这个文件是整个 ingest 包里唯一用 cgo 的地方：H.264 解码交给 FFmpeg，Go 自己不解。
//
// 为什么在这里编不过也没关系：文件顶部有 build tag（libavcodec && cgo），
// 不加 -tags libavcodec 时它根本不参与编译，所以 go build ./... 在任何机器上都能过。
// 真要用解码功能，系统里必须有 FFmpeg 开发库：pkg-config、libavcodec、libavutil、libswscale。

import (
	"fmt"
	"unsafe"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
)

// h264Decoder 是一个很小的 FFmpeg 解码器包装。四个字段一一对应 FFmpeg 的几种对象，
// 都是 C 里分配、C 里释放，Go 这边只持有指针：
//   - codec：解码器上下文，存参数和内部状态；
//   - packet：送进去的压缩数据（一个 access unit，也就是一整帧的所有 NAL）；
//   - frame：解码出来的原始 YUV 画面；
//   - bgr：转成 BGR24 之后的画面，给 Go 用；
//   - scale：YUV→BGR 的转换器，会缓存，避免每帧重建。
type h264Decoder struct {
	codec  *C.AVCodecContext
	packet *C.AVPacket
	frame  *C.AVFrame
	bgr    *C.AVFrame
	scale  *C.struct_SwsContext
}

// newH264Decoder 准备一个 H.264 解码器，并把解码线程设成“切片级”。
//
// 为什么不用帧级多线程（FF_THREAD_FRAME）：那种模式会先攒几帧再批量解，
// 白送一帧以上的延迟；切片级是在同一帧内部并行，几乎不加延迟，对实时拉流更合适。
func newH264Decoder() (*h264Decoder, error) {
	codec := C.avcodec_find_decoder(C.AV_CODEC_ID_H264)
	if codec == nil {
		return nil, fmt.Errorf("libavcodec 无 H.264 解码器")
	}
	d := &h264Decoder{
		codec: C.avcodec_alloc_context3(codec), packet: C.av_packet_alloc(),
		frame: C.av_frame_alloc(), bgr: C.av_frame_alloc(),
	}
	if d.codec == nil || d.packet == nil || d.frame == nil || d.bgr == nil {
		d.close()
		return nil, fmt.Errorf("无法分配 H.264 解码缓冲")
	}
	// 切片线程降低解码延迟，同时保留 H.264 本身需要的帧重排。
	d.codec.thread_count = 0
	d.codec.thread_type = C.FF_THREAD_SLICE
	if status := C.avcodec_open2(d.codec, codec, nil); status < 0 {
		d.close()
		return nil, avError("打开 H.264 解码器", status)
	}
	return d, nil
}

// close 按分配的反向顺序释放所有 C 对象。
// 这些内存是 C 里 malloc 的，Go 的垃圾回收看不见，不手动释放就是纯漏。
func (d *h264Decoder) close() {
	C.sws_freeContext(d.scale)
	C.av_frame_free(&d.frame)
	C.av_frame_free(&d.bgr)
	C.av_packet_free(&d.packet)
	C.avcodec_free_context(&d.codec)
}

// send 把一整帧（已经拼好的 NAL 列表）塞给解码器。
//
// 两个细节值得记住：
//   - RTP 里传的 NAL 没有起始码，FFmpeg 要的是 Annex B（每个 NAL 前加 00 00 01），先转一遍；
//   - 用 av_new_packet 而不是自己 make 一块内存，是因为 FFmpeg 要求输入缓冲区尾部有填充
//     （它做 SIMD 时会越过末尾几个字节读），直接传 Go 切片有越界风险。
//
// pts 必须原样用 RTP 时间戳，不能自己编：后面就是靠这个数字，把解码出的画面和
// 这帧的包序号、时间戳、绝对时间对上的。
func (d *h264Decoder) send(au [][]byte, pts int64) error {
	annexB, err := h264.AnnexB(au).Marshal()
	if err != nil {
		return err
	}
	// av_new_packet 分配 FFmpeg 要求的尾部填充，且数据由解码器自行持有。
	if status := C.av_new_packet(d.packet, C.int(len(annexB))); status < 0 {
		return avError("分配 H.264 数据包", status)
	}
	defer C.av_packet_unref(d.packet)
	copy(unsafe.Slice((*byte)(unsafe.Pointer(d.packet.data)), len(annexB)), annexB)
	d.packet.pts = C.int64_t(pts)
	if status := C.avcodec_send_packet(d.codec, d.packet); status < 0 {
		return avError("提交 H.264 数据包", status)
	}
	return nil
}

// receive 往外取一帧解码结果。ready=false 不是出错，而是“包还不够，解码器攒着”：
// FFmpeg 用 AVERROR(EAGAIN) 表达这个意思，但它同时也会用负数表示真错误，所以要分开判断。
func (d *h264Decoder) receive() (pts int64, width, height int, ready bool, err error) {
	status := C.avcodec_receive_frame(d.codec, d.frame)
	if C.no_frame(status) != 0 {
		return 0, 0, 0, false, nil
	}
	if status < 0 {
		return 0, 0, 0, false, avError("读取解码帧", status)
	}
	return int64(d.frame.pts), int(d.frame.width), int(d.frame.height), true, nil
}

// pixels 把刚解出来的 YUV 画面转成 BGR24，并拷成一段连续内存交给 Go。
// 转 BGR 是为了和后面的 Python/OpenCV 链路对齐（cv2 默认就是 BGR），
// 免得下游还要再翻一次颜色通道。每次都是新分配，调用方拿着不会被下一帧覆盖。
func (d *h264Decoder) pixels() ([]byte, error) {
	size := C.av_image_get_buffer_size(C.AV_PIX_FMT_BGR24, d.frame.width, d.frame.height, 1)
	if size <= 0 {
		return nil, avError("计算 BGR 图像大小", size)
	}
	data := make([]byte, int(size))
	if status := C.copy_bgr(&d.scale, d.frame, d.bgr, (*C.uint8_t)(unsafe.Pointer(&data[0])), size); status < 0 {
		return nil, avError("转换为 BGR24", status)
	}
	return data, nil
}

// avError 把 FFmpeg 的数字错误码翻成一句人话，不然报错只剩一个负数，根本没法查。
func avError(operation string, status C.int) error {
	var message [128]C.char
	C.av_strerror(status, &message[0], C.size_t(len(message)))
	return fmt.Errorf("%s: %s", operation, C.GoString(&message[0]))
}

package logbody

import (
	"bytes"
	"compress/flate"
	"errors"
	"io"
	"sync"
)

// Codec 说明存下的字节用什么编码。取值存在 SQLite 里，所以含义永远不变。
type Codec int64

const (
	CodecRaw   Codec = 0
	CodecFlate Codec = 1
)

// ErrCorrupt 表示存下的字节解不出当初存入的内容。
var ErrCorrupt = errors.New("logbody: corrupt stored data")

// 每个 flate writer 要分配约 1 MB，所以复用，不为每个块新建。
var writers = sync.Pool{New: func() any {
	w, _ := flate.NewWriter(io.Discard, flate.DefaultCompression)
	return w
}}

var readers = sync.Pool{New: func() any {
	return flate.NewReader(bytes.NewReader(nil))
}}

// Pack 压缩 b 用于存储。压不小的内容（图片、压缩包之类）原样保存，省得每次读取
// 都白白解压一遍。
func Pack(b []byte) (Codec, []byte) {
	var buf bytes.Buffer
	buf.Grow(len(b)/2 + 64)

	w := writers.Get().(*flate.Writer)
	defer writers.Put(w)
	w.Reset(&buf)
	// 写 bytes.Buffer 不会失败。
	_, _ = w.Write(b)
	_ = w.Close()

	if buf.Len() >= len(b) {
		return CodecRaw, b
	}
	return CodecFlate, buf.Bytes()
}

// Unpack 还原 Pack 的结果。size 是当初交给 Pack 的长度，解出来的长度对不上，说明
// 数据已损坏，不能用。裸 DEFLATE 不带校验和，知道内容哈希的调用方还应核对哈希。
func Unpack(codec Codec, data []byte, size int) ([]byte, error) {
	switch codec {
	case CodecRaw:
		if len(data) != size {
			return nil, ErrCorrupt
		}
		return data, nil
	case CodecFlate:
	default:
		return nil, ErrCorrupt
	}

	r := readers.Get().(io.ReadCloser)
	defer readers.Put(r)
	if err := r.(flate.Resetter).Reset(bytes.NewReader(data), nil); err != nil {
		return nil, errors.Join(ErrCorrupt, err)
	}

	// 多读 size 之后的一个字节，就能把超长的流和长度正好的区分开。
	out := make([]byte, 0, size)
	buf := bytes.NewBuffer(out)
	if _, err := buf.ReadFrom(io.LimitReader(r, int64(size)+1)); err != nil {
		return nil, errors.Join(ErrCorrupt, err)
	}
	if buf.Len() != size {
		return nil, ErrCorrupt
	}
	return buf.Bytes(), nil
}

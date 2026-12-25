package logbody

import (
	"encoding/binary"
	"errors"
)

// 一行日志记录的四份快照，顺序与正文记录一致。
const (
	SlotDownstreamRequest = iota
	SlotUpstreamRequest
	SlotUpstreamResponse
	SlotDownstreamResponse
	SlotCount
)

const recordVersion = 1

// 正文记录里的标志位，文本和二进制的位置各带一个字节。
const (
	flagTruncated = 1 << iota
	// flagSameChunks 表示沿用前一个位置的块列表：上游请求没有改写过，或者两侧
	// 看到的是同一个响应。
	flagSameChunks
)

// ErrBadRecord 表示正文记录解不开。
var ErrBadRecord = errors.New("logbody: malformed body record")

// SlotBody 是一个位置的正文入库后的形式：怎样输出，采集到的字节在哪些块里。
type SlotBody struct {
	Kind      BodyKind
	Length    int64
	Truncated bool
	// Captured 是 Chunks 里所有块的总字节数。
	Captured int64
	// Chunks 是块的 id，按在正文里的顺序排列。
	Chunks []int64
}

// Record 是一行日志的正文入库后的形式。
type Record [SlotCount]SlotBody

// Empty 判断记录里是否没有任何值得存的位置。
func (r *Record) Empty() bool {
	for i := range r {
		if r[i].Kind != KindNone {
			return false
		}
	}
	return true
}

// AppendRecord 编码 r。块 id 存成 varint 差值：id 按插入顺序分配，一段正文的新
// 块彼此相邻，大多数差值只占一个字节。200 个块约 250 字节，存 SHA-256 哈希则要
// 6.4 KB。
//
//	uvarint version
//	每个位置：byte kind
//	  omitted:      uvarint length
//	  text, binary: uvarint length, byte flags,
//	                不沿用块列表时再接：uvarint captured, uvarint n, n 个 varint 差值
func AppendRecord(dst []byte, r *Record) []byte {
	dst = binary.AppendUvarint(dst, recordVersion)
	for i := range r {
		slot := &r[i]
		dst = append(dst, byte(slot.Kind))
		switch slot.Kind {
		case KindOmitted:
			dst = binary.AppendUvarint(dst, uint64(slot.Length))
		case KindText, KindBinary:
			dst = binary.AppendUvarint(dst, uint64(slot.Length))
			var flags byte
			if slot.Truncated {
				flags |= flagTruncated
			}
			same := i > 0 && sameChunks(&r[i-1], slot)
			if same {
				flags |= flagSameChunks
			}
			dst = append(dst, flags)
			if same {
				continue
			}
			dst = binary.AppendUvarint(dst, uint64(slot.Captured))
			dst = binary.AppendUvarint(dst, uint64(len(slot.Chunks)))
			var previous int64
			for _, id := range slot.Chunks {
				dst = binary.AppendVarint(dst, id-previous)
				previous = id
			}
		}
	}
	return dst
}

// sameChunks 判断一个位置的字节是否已由前一个位置列出。
func sameChunks(previous, slot *SlotBody) bool {
	if (previous.Kind != KindText && previous.Kind != KindBinary) ||
		previous.Captured != slot.Captured || len(previous.Chunks) != len(slot.Chunks) ||
		len(slot.Chunks) == 0 {
		return false
	}
	for i := range slot.Chunks {
		if previous.Chunks[i] != slot.Chunks[i] {
			return false
		}
	}
	return true
}

// DecodeRecord 是 AppendRecord 的逆操作，凡是 AppendRecord 不会写出的内容一律
// 拒绝：只解对一半的记录，会让正文指向错误的块。
func DecodeRecord(b []byte) (Record, error) {
	var r Record
	d := decoder{b: b}
	if d.uvarint() != recordVersion {
		return r, ErrBadRecord
	}
	for i := range r {
		slot := &r[i]
		slot.Kind = BodyKind(d.byte())
		switch slot.Kind {
		case KindNone:
		case KindOmitted:
			slot.Length = d.length()
		case KindText, KindBinary:
			slot.Length = d.length()
			flags := d.byte()
			if flags&^(flagTruncated|flagSameChunks) != 0 {
				d.fail()
			}
			slot.Truncated = flags&flagTruncated != 0
			if flags&flagSameChunks != 0 {
				previous := r[max(i-1, 0)]
				if i == 0 || (previous.Kind != KindText && previous.Kind != KindBinary) ||
					len(previous.Chunks) == 0 {
					d.fail()
					break
				}
				slot.Captured, slot.Chunks = previous.Captured, previous.Chunks
				continue
			}
			slot.Captured = d.length()
			n := d.uvarint()
			// 每个块至少 1 字节，最多 MaxChunk 字节。
			if d.err != nil || n > uint64(slot.Captured) ||
				uint64(slot.Captured) > n*MaxChunk || slot.Captured > slot.Length {
				d.fail()
				break
			}
			slot.Chunks = make([]int64, n)
			var previous int64
			for j := range slot.Chunks {
				previous += d.varint()
				if previous <= 0 {
					d.fail()
					break
				}
				slot.Chunks[j] = previous
			}
		default:
			d.fail()
		}
		if d.err != nil {
			return Record{}, d.err
		}
	}
	if d.err == nil && len(d.b) != 0 {
		d.fail()
	}
	if d.err != nil {
		return Record{}, d.err
	}
	return r, nil
}

// decoder 读取一条记录并记住第一个错误，调用方只需检查一次。
type decoder struct {
	b   []byte
	err error
}

func (d *decoder) fail() { d.err = ErrBadRecord }

func (d *decoder) byte() byte {
	if d.err != nil || len(d.b) == 0 {
		d.fail()
		return 0
	}
	v := d.b[0]
	d.b = d.b[1:]
	return v
}

func (d *decoder) uvarint() uint64 {
	if d.err != nil {
		return 0
	}
	v, n := binary.Uvarint(d.b)
	if n <= 0 {
		d.fail()
		return 0
	}
	d.b = d.b[n:]
	return v
}

func (d *decoder) varint() int64 {
	if d.err != nil {
		return 0
	}
	v, n := binary.Varint(d.b)
	if n <= 0 {
		d.fail()
		return 0
	}
	d.b = d.b[n:]
	return v
}

// length 读取一个字节数，它必须放得进 int64。
func (d *decoder) length() int64 {
	v := d.uvarint()
	if v > 1<<62 {
		d.fail()
		return 0
	}
	return int64(v)
}

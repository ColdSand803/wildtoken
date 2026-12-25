package logbody

import "bytes"

// Chunk 是正文切出的一块，正要存入库里。
type Chunk struct {
	Hash Hash
	// Data 与切出它的正文共用内存；正文由多段拼成时，跨段的块是复制出来的。
	Data []byte
	// Codec 和 Packed 是入库时的形式，只有确认是新块才填：重发的对话大部分早已
	// 入库，根本不用压缩。
	Codec  Codec
	Packed []byte
}

// Pack 压缩这个块，已经压缩过就跳过。
func (c *Chunk) Pack() {
	if c.Packed == nil {
		c.Codec, c.Packed = Pack(c.Data)
	}
}

// PreparedSlot 是算好哈希、切好块的一份快照。
type PreparedSlot struct {
	// Snapshot 为 nil 表示这一行没有这份快照。
	Snapshot *Snapshot
	MetaHash Hash
	// Chunks 按顺序存放采集到的正文字节。
	Chunks []*Chunk
}

// Prepared 是一行日志的全部快照，可以直接入库。
type Prepared [SlotCount]PreparedSlot

// Batch 切分一次写入里的各份快照。
//
// 同一批的行常有相同的块，比如一段对话的相邻几轮、一个请求和它的重试。所以每个
// 不同的哈希只留一个 *Chunk，最多压缩一次。
type Batch struct {
	chunks map[Hash]*Chunk
	order  []*Chunk
}

func NewBatch() *Batch {
	return &Batch{chunks: map[Hash]*Chunk{}}
}

// Chunks 按首次切出的顺序列出这一批里不重复的块。
func (b *Batch) Chunks() []*Chunk { return b.order }

// Prepare 为一行日志的快照算哈希并切块。
//
// 两份请求之间、两份响应之间，往往就是同一份快照，或者字节相同：上游请求没有
// 改写过，两侧看到的是同一个响应。这样的位置直接用前一个位置的哈希和块，不再对
// 正文算第二遍哈希。
func (b *Batch) Prepare(snapshots [SlotCount]*Snapshot) *Prepared {
	var p Prepared
	for i, s := range snapshots {
		if s == nil {
			continue
		}
		slot := &p[i]
		slot.Snapshot = s

		var previous *Snapshot
		if i > 0 {
			previous = snapshots[i-1]
		}
		if previous != nil && (previous == s || bytes.Equal(previous.Meta, s.Meta)) {
			slot.MetaHash = p[i-1].MetaHash
		} else {
			slot.MetaHash = Sum(s.Meta)
		}

		if !hasBytes(s.Body) {
			continue
		}
		if previous != nil && hasBytes(previous.Body) && sameBodyBytes(previous.Body, s.Body) {
			slot.Chunks = p[i-1].Chunks
			continue
		}
		pieces := Split(s.Body.Data)
		if s.Body.parts != nil {
			pieces = splitParts(s.Body.parts)
		}
		for _, piece := range pieces {
			h := Sum(piece)
			c := b.chunks[h]
			if c == nil {
				c = &Chunk{Hash: h, Data: piece}
				b.chunks[h] = c
				b.order = append(b.order, c)
			}
			slot.Chunks = append(slot.Chunks, c)
		}
	}
	return &p
}

// Record 列出这一行的各段正文，块用入库后分到的 id 表示。
func (p *Prepared) Record(idOf func(*Chunk) int64) Record {
	var r Record
	for i := range p {
		s := p[i].Snapshot
		if s == nil || s.Body == nil {
			continue
		}
		body, slot := s.Body, &r[i]
		slot.Kind, slot.Length = body.Kind, body.Length
		if body.Kind != KindText && body.Kind != KindBinary {
			continue
		}
		slot.Truncated = body.Truncated
		slot.Captured = int64(body.capturedBytes())
		slot.Chunks = make([]int64, len(p[i].Chunks))
		for j, c := range p[i].Chunks {
			slot.Chunks[j] = idOf(c)
		}
	}
	return r
}

// hasBytes 判断正文有没有采集到需要存储的字节。
func hasBytes(body *Body) bool {
	return body != nil && (body.Kind == KindText || body.Kind == KindBinary) && body.capturedBytes() > 0
}

func sameBodyBytes(a, b *Body) bool {
	return a == b || (a.parts == nil && b.parts == nil && sameBytes(a.Data, b.Data))
}

// sameBytes 比较两段正文，共用缓冲区时开销很小。
func sameBytes(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 || &a[0] == &b[0] {
		return true
	}
	return bytes.Equal(a, b)
}

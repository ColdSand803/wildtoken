package logbody

import (
	"bytes"
	"strings"
	"unicode/utf8"
)

// BodyKind 说明采集到的正文怎样输出。取值存在正文记录里，所以含义永远不变。
type BodyKind uint8

const (
	// KindNone 是没有 body 键的快照。
	KindNone BodyKind = 0
	// KindText 是合法的 UTF-8，输出为 {"text": ...}。
	KindText BodyKind = 1
	// KindBinary 是其他所有内容，输出为 base64。
	KindBinary BodyKind = 2
	// KindOmitted 是因采集上限为 0 而没留下的正文，只知道长度。
	KindOmitted BodyKind = 3
)

// retainedSlack 是采集结果可以连带留住多少缓冲区的余量：缓冲区超过自身长度的两
// 倍再加这么多，就复制出来。采到整段正文时直接共用缓冲区；50 MiB 的正文只采
// 1 MiB 时则会复制，排队的日志就不会把请求的其余部分留在内存里。
const retainedSlack = 64 << 10

// Body 是采集到的请求或响应正文。
type Body struct {
	Kind BodyKind
	// Data 是采集到的前缀，可能与调用方共用缓冲区，从不修改。由多段拼成的正文
	// 放在 parts 里，这时 Data 为 nil。
	Data []byte
	// Length 是整段正文的长度，没采到的部分也算。
	Length    int64
	Truncated bool
	parts     [][]byte
	captured  int
}

// TextBodyFromParts 接收限定了大小的 UTF-8 采集结果。各段必须不可变，也不能连带
// 留住上传内容里没采集的部分。
func TextBodyFromParts(parts [][]byte, originalLength int) *Body {
	if len(parts) == 1 {
		return &Body{Kind: KindText, Data: parts[0], Length: int64(originalLength), Truncated: len(parts[0]) < originalLength}
	}
	captured := 0
	for _, part := range parts {
		captured += len(part)
	}
	return &Body{Kind: KindText, parts: parts, captured: captured,
		Length: int64(originalLength), Truncated: captured < originalLength}
}

func (b *Body) capturedBytes() int {
	if b.parts != nil {
		return b.captured
	}
	return len(b.Data)
}

func (b *Body) text() string {
	if b.parts == nil {
		return string(b.Data)
	}
	var text strings.Builder
	text.Grow(b.captured)
	for _, part := range b.parts {
		text.Write(part)
	}
	return text.String()
}

// CaptureBody 从全长为 originalLength 的正文里最多采集 budget 字节；传入的 body
// 可能已经只是它的前缀。
//
// 文本在 UTF-8 边界处截断，仍存为文本；不是 UTF-8 的存为二进制。budget 为 0 时
// 只留长度。
func CaptureBody(body []byte, budget, originalLength int) *Body {
	if budget == 0 {
		return &Body{Kind: KindOmitted, Length: int64(originalLength)}
	}
	if len(body) == 0 {
		return &Body{Kind: KindText, Data: []byte{}, Length: int64(originalLength)}
	}

	slice := body[:min(len(body), budget)]
	if text, ok := validTextPrefix(body, slice, originalLength); ok {
		return &Body{
			Kind:      KindText,
			Data:      shed(text),
			Length:    int64(originalLength),
			Truncated: len(text) < originalLength,
		}
	}
	return &Body{
		Kind:      KindBinary,
		Data:      shed(slice),
		Length:    int64(originalLength),
		Truncated: len(slice) < originalLength,
	}
}

// validTextPrefix 返回 slice 里最长的合法 UTF-8 前缀；正文根本不是文本时
// ok=false。
func validTextPrefix(body, slice []byte, originalLength int) ([]byte, bool) {
	if len(body) == originalLength {
		// 正文是完整的，可以先整段校验，再把前缀退回到字符边界。下标等于长度时
		// 本来就在边界上，所以循环条件到那里为止。
		if !utf8.Valid(body) {
			return nil, false
		}
		cutoff := len(slice)
		for cutoff > 0 && cutoff < len(body) && !utf8.RuneStart(body[cutoff]) {
			cutoff--
		}
		return body[:cutoff], true
	}

	// 手里只有较长正文的前缀。末尾出现半个字符是意料之中的，最多丢掉 UTFMax-1
	// 个字节；再往前还有非法字节就算二进制，和完整正文的判断一样。如果一直逐
	// 字节后退，每退一步都要重新校验整个前缀：1 MiB 的内容中间有一个坏字节，
	// 曾经花掉 13 秒。
	for back := 0; back < utf8.UTFMax && back <= len(slice); back++ {
		if prefix := slice[:len(slice)-back]; utf8.Valid(prefix) {
			if len(prefix) == 0 && len(slice) > 0 {
				return nil, false
			}
			return prefix, true
		}
	}
	return nil, false
}

// shed 在采集结果会连带留住大得多的缓冲区时，把它复制出来。
func shed(data []byte) []byte {
	if cap(data) > 2*len(data)+retainedSlack {
		return bytes.Clone(data)
	}
	return data
}

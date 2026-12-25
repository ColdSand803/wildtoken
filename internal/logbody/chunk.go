// Package logbody 按内容存储采集到的请求和响应正文。
//
// 编码工具每轮都重发整段对话，相邻请求的正文几乎完全相同。正文在哪里切由内容
// 决定，不按固定偏移：末尾追加一轮，前面的切点都不动，只有它碰到的块是新的；
// 一个块不管出现在多少段正文里，都只存一份。
package logbody

import "crypto/sha256"

// 块的大小，单位为字节。一个块开头的 minChunk 字节内不切，到 MaxChunk 必切，
// 两者之间平均每 avgChunk 字节切一刀。
const (
	minChunk = 2 << 10
	avgChunk = 8 << 10
	MaxChunk = 64 << 10
)

// cutShift 把 64 位的 gear 哈希变成平均每 avgChunk 字节发生一次的事件：哈希的高
// 13 位全为 0 时切一刀。
const cutShift = 64 - 13

// gear 为每个字节值存一个伪随机数，由固定种子的 splitmix64 生成。在这里生成而不
// 取自现成的库，同一段正文在每次构建里的切法才都一样。换了表，新正文就不再与已
// 存的共用块；损失的是空间，不是正确性，因为正文总是按自己的块列表拼回，与当初
// 怎么切无关。
var gear = func() (table [256]uint64) {
	x := uint64(0x77696c64746f6b6e) // "wildtokn"
	for i := range table {
		x += 0x9e3779b97f4a7c15
		z := x
		z = (z ^ z>>30) * 0xbf58476d1ce4e5b9
		z = (z ^ z>>27) * 0x94d049bb133111eb
		table[i] = z ^ z>>31
	}
	return table
}()

// Hash 按内容标识一个块或一份元数据。
type Hash = [sha256.Size]byte

// Sum 计算一段内容在压缩之前的哈希。
func Sum(b []byte) Hash { return sha256.Sum256(b) }

// Split 按内容把 b 切成若干块。各块与 b 共用内存，依次相连就是 b；b 为空时没有块。
func Split(b []byte) [][]byte {
	var chunks [][]byte
	for len(b) > 0 {
		n := cut(b)
		chunks = append(chunks, b[:n])
		b = b[n:]
	}
	return chunks
}

// splitParts 的切点与 Split 相同，只复制跨段的块。
func splitParts(parts [][]byte) [][]byte {
	var chunks [][]byte
	startPart, startOffset, size := 0, 0, 0
	var h uint64
	for i, part := range parts {
		for offset := 0; offset < len(part); {
			skip := min(max(0, minChunk-size), len(part)-offset)
			offset += skip
			size += skip
			for offset < len(part) && size < MaxChunk {
				h = (h << 1) + gear[part[offset]]
				offset++
				size++
				if h>>cutShift == 0 {
					break
				}
			}
			if size == MaxChunk || size > minChunk && h>>cutShift == 0 {
				chunks = append(chunks, joinChunk(parts, startPart, startOffset, i, offset, size))
				startPart, startOffset, size, h = i, offset, 0, 0
			}
		}
		if size == 0 {
			startPart, startOffset = i+1, 0
		}
	}
	if size > 0 {
		last := len(parts) - 1
		chunks = append(chunks, joinChunk(parts, startPart, startOffset, last, len(parts[last]), size))
	}
	return chunks
}

func joinChunk(parts [][]byte, first, start, last, end, size int) []byte {
	if first == last {
		return parts[first][start:end]
	}
	chunk := make([]byte, 0, size)
	chunk = append(chunk, parts[first][start:]...)
	for _, part := range parts[first+1 : last] {
		chunk = append(chunk, part...)
	}
	return append(chunk, parts[last][:end]...)
}

// cut 返回下一个块的长度。某个位置的 gear 哈希只取决于它前面的 64 个字节，所以
// 切点跟着周围的内容走，与它在正文里的偏移无关。
func cut(b []byte) int {
	n := len(b)
	if n <= minChunk {
		return n
	}
	n = min(n, MaxChunk)
	var h uint64
	for i := minChunk; i < n; i++ {
		h = (h << 1) + gear[b[i]]
		if h>>cutShift == 0 {
			return i + 1
		}
	}
	return n
}

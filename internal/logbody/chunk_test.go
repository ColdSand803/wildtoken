package logbody

import (
	"bytes"
	"math/rand/v2"
	"slices"
	"testing"
)

func TestSplitPartsUsesTheSameBoundaries(t *testing.T) {
	for _, in := range [][]byte{randomBody(256<<10, 42), bytes.Repeat([]byte("x"), 256<<10)} {
		want := Split(in)
		for _, width := range []int{1, minChunk - 1, minChunk, MaxChunk, 80000} {
			parts := [][]byte{nil}
			for p := range slices.Chunk(in, width) {
				parts = append(parts, p, nil)
			}
			if got := splitParts(parts); !slices.EqualFunc(got, want, bytes.Equal) {
				t.Fatalf("part width %d produced different chunks", width)
			}
		}
	}
}

// randomBody 充当请求正文：随机字节的切法和真实文本一样，种子固定，失败可以重现。
func randomBody(n int, seed uint64) []byte {
	r := rand.New(rand.NewPCG(seed, seed))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

func TestSplitRebuildsTheInput(t *testing.T) {
	for _, n := range []int{0, 1, minChunk - 1, minChunk, minChunk + 1, MaxChunk, MaxChunk + 1, 1 << 20} {
		in := randomBody(n, uint64(n))
		chunks := Split(in)

		if got := bytes.Join(chunks, nil); !bytes.Equal(got, in) {
			t.Fatalf("%d bytes: rebuilt input differs", n)
		}
		if n == 0 && len(chunks) != 0 {
			t.Fatalf("empty input gave %d chunks", len(chunks))
		}
		for i, c := range chunks {
			last := i == len(chunks)-1
			if len(c) > MaxChunk || len(c) == 0 || (!last && len(c) < minChunk) {
				t.Fatalf("%d bytes: chunk %d is %d bytes", n, i, len(c))
			}
		}
	}
}

// 切点属于存储格式：改了 gear 表或切分规则，新正文就不能再与任何已存的正文共用
// 块。这里把切点固定下来，要改只能是有意的决定，不会是失手。
func TestSplitCutsWhereItAlwaysHas(t *testing.T) {
	var offsets []int
	position := 0
	for _, c := range Split(randomBody(64<<10, 42)) {
		position += len(c)
		offsets = append(offsets, position)
	}
	want := []int{26177, 32033, 34952, 51676, 56773, 65536}
	if len(offsets) != len(want) {
		t.Fatalf("cut at %v, want %v", offsets, want)
	}
	for i := range want {
		if offsets[i] != want[i] {
			t.Fatalf("cut at %v, want %v", offsets, want)
		}
	}
}

// 这个包就为这条性质而存在：对话多了一轮，或者中间改了一个字节，几乎每个块都和
// 之前那份相同。
func TestSplitSurvivesLocalEdits(t *testing.T) {
	base := randomBody(1<<20, 11)

	inserted := append(append(bytes.Clone(base[:len(base)/2]), "one new turn"...), base[len(base)/2:]...)
	appended := append(bytes.Clone(base), randomBody(4<<10, 12)...)
	edited := bytes.Clone(base)
	edited[len(edited)/3] ^= 0xff

	known := map[Hash]bool{}
	for _, c := range Split(base) {
		known[Sum(c)] = true
	}

	for name, in := range map[string][]byte{"insert": inserted, "append": appended, "edit": edited} {
		fresh := 0
		for _, c := range Split(in) {
			if !known[Sum(c)] {
				fresh++
			}
		}
		// 改动所在的块会变；切点跟着移动时，再多出一两块。
		if fresh > 3 {
			t.Errorf("%s: %d new chunks, want at most 3", name, fresh)
		}
	}
}

// 存储空间是按这个平均值估算的；偏离太多，重发一段对话要占的空间就会悄悄改变。
func TestSplitAveragesNearTarget(t *testing.T) {
	in := randomBody(8<<20, 3)
	average := len(in) / len(Split(in))
	if average < avgChunk || average > 2*avgChunk {
		t.Fatalf("average chunk %d bytes, want about %d to %d", average, avgChunk, 2*avgChunk)
	}
}

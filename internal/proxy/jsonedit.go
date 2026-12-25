package proxy

import (
	"sort"
)

// 改写请求体靠拼接字节，不先解码再编码。以前重新编码会给顶层键排序、去掉所有
// 嵌套值里的空白，还把 <、>、& 转义成 \u003c 之类；只改一个字段，上游看到的整个
// 请求体都变了。

// member 是 JSON 对象的一个键，以及它的值所在的字节范围。
type member struct {
	name       string
	start, end int
}

// jsonEdit 把 body[start:end] 替换为 text；start == end 时是插入。
type jsonEdit struct {
	start, end int
	text       []byte
}

// insertMember 把 text（一个 `"name":value` 键值对）插入对象。对象由给定的成员
// 和右花括号位置确定，各位置都以 base 为基准。插在最后一个成员之后；空对象则
// 插在右花括号之前。
func insertMember(base int, members []member, closing int, text string) jsonEdit {
	if len(members) == 0 {
		return jsonEdit{start: base + closing, end: base + closing, text: []byte(text)}
	}
	at := base + members[len(members)-1].end
	return jsonEdit{start: at, end: at, text: []byte("," + text)}
}

// applyEdits 返回改动后的 body；没有改动时就是 body 本身。各处改动不能重叠。
func applyEdits(body []byte, edits []jsonEdit) []byte {
	if len(edits) == 0 {
		return body
	}
	out := make([]byte, 0, sortEdits(body, edits))
	last := 0
	for _, edit := range edits {
		out = append(out, body[last:edit.start]...)
		out = append(out, edit.text...)
		last = edit.end
	}
	return append(out, body[last:]...)
}

func sortEdits(body []byte, edits []jsonEdit) int {
	sort.SliceStable(edits, func(i, j int) bool { return edits[i].start < edits[j].start })
	size := len(body)
	for _, edit := range edits {
		size += len(edit.text) - (edit.end - edit.start)
	}
	return size
}

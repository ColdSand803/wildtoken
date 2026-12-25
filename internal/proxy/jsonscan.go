package proxy

import (
	"bytes"
	"encoding/json"
	"strconv"
	"unicode/utf8"
)

// 下面的扫描直接在原字节上遍历 JSON，校验规则与 encoding/json 一致。以前用
// json.Decoder，它把每个请求体复制进自己的缓冲区，缓冲区增长时又反复复制：1 MiB
// 的请求还没开始改写，就已经用掉 4 MiB。

// objectMembers 按顺序列出 body 所含对象的成员，重复的也列出，并给出右花括号的
// 偏移。不计两端空白，body 必须恰好是一个 JSON 对象，也就是 json.Unmarshal
// 接受的内容，否则 ok 为 false。
//
// 名称解码后再比较，所以 "mod\u0065l" 在这里就是 model，任何上游 JSON 解析器也
// 都这样认。
func objectMembers(body []byte) (members []member, closing int, ok bool) {
	members, closing, _, ok = scanObject(body)
	return members, closing, ok
}

// scanObject 同 objectMembers，另外还判断 body 里的数字是否都在 float64 范围内。
// 解码到接口值（例如 map[string]any）时，遇到超出范围的数字会失败，代替这种
// 解码的调用方因此也在同样情况下放弃。
func scanObject(body []byte) (members []member, closing int, numbersFit, ok bool) {
	numbersFit = true
	i := skipJSONSpace(body, 0)
	if i >= len(body) || body[i] != '{' {
		return nil, 0, false, false
	}

	i = skipJSONSpace(body, i+1)
	if i < len(body) && body[i] == '}' {
		closing = i
	} else {
		for {
			if i >= len(body) || body[i] != '"' {
				return nil, 0, false, false
			}
			nameEnd := skipJSONString(body, i)
			if nameEnd < 0 {
				return nil, 0, false, false
			}
			name := memberName(body[i:nameEnd])

			i = skipJSONSpace(body, nameEnd)
			if i >= len(body) || body[i] != ':' {
				return nil, 0, false, false
			}
			start := skipJSONSpace(body, i+1)
			// 此时已打开的容器只有这个对象。
			end := skipJSONValue(body, start, 1, &numbersFit)
			if end < 0 {
				return nil, 0, false, false
			}
			members = append(members, member{name: name, start: start, end: end})

			i = skipJSONSpace(body, end)
			if i >= len(body) || body[i] != ',' {
				break
			}
			i = skipJSONSpace(body, i+1)
		}
		if i >= len(body) || body[i] != '}' {
			return nil, 0, false, false
		}
		closing = i
	}

	if skipJSONSpace(body, closing+1) != len(body) {
		return nil, 0, false, false
	}
	return members, closing, numbersFit, true
}

// maxJSONDepth 是 encoding/json 的嵌套上限：同时打开的容器超过它，
// json.Unmarshal 就不认作 JSON，这里也不认。
const maxJSONDepth = 10000

// skipJSONValue 返回紧跟在 i 处那个值之后的偏移，没有值时返回 -1。open 是已经
// 包着它的容器数；遇到 float64 放不下的数字，把 numbersFit 置为 false。遍历自己
// 维护栈，每层嵌套只花一个字节，而不是一个栈帧。
func skipJSONValue(body []byte, i, open int, numbersFit *bool) int {
	var stack []byte
	for {
		i = skipJSONSpace(body, i)
		if i >= len(body) {
			return -1
		}

		switch c := body[i]; {
		case c == '{' || c == '[':
			// encoding/json 把空容器也计入嵌套上限。
			if open+len(stack)+1 > maxJSONDepth {
				return -1
			}
			closer := byte('}')
			if c == '[' {
				closer = ']'
			}
			if next := skipJSONSpace(body, i+1); next < len(body) && body[next] == closer {
				i = next + 1
				break
			}
			stack = append(stack, closer)
			if c == '{' {
				i = skipJSONKey(body, i+1)
			} else {
				i++
			}
			if i < 0 {
				return -1
			}
			continue
		case c == '"':
			i = skipJSONString(body, i)
		case c == '-' || (c >= '0' && c <= '9'):
			start := i
			i = skipJSONNumber(body, i)
			if i >= 0 && !numberFitsFloat64(body[start:i]) {
				*numbersFit = false
			}
		default:
			i = skipJSONLiteral(body, i)
		}
		if i < 0 {
			return -1
		}

		// 一个值已结束：逐层关闭容器，直到某个容器还要读下一个值。
		for {
			if len(stack) == 0 {
				return i
			}
			i = skipJSONSpace(body, i)
			if i >= len(body) {
				return -1
			}
			closer := stack[len(stack)-1]
			if body[i] == ',' {
				if closer == '}' {
					i = skipJSONKey(body, i+1)
				} else {
					i++
				}
				if i < 0 {
					return -1
				}
				break
			}
			if body[i] != closer {
				return -1
			}
			stack = stack[:len(stack)-1]
			i++
		}
	}
}

// skipJSONKey 读取对象的键及其冒号，返回对应值的起始位置；格式不对时返回 -1。
func skipJSONKey(body []byte, i int) int {
	i = skipJSONSpace(body, i)
	if i >= len(body) || body[i] != '"' {
		return -1
	}
	if i = skipJSONString(body, i); i < 0 {
		return -1
	}
	i = skipJSONSpace(body, i)
	if i >= len(body) || body[i] != ':' {
		return -1
	}
	return i + 1
}

// skipJSONString 返回紧跟在字符串之后的偏移，i 是字符串开头的引号；不合法时返回
// -1。0x80 及以上的字节照样放行：encoding/json 把无效的 UTF-8 解码成 U+FFFD，
// 而不是拒绝。
func skipJSONString(body []byte, i int) int {
	for i++; i < len(body); i++ {
		switch c := body[i]; {
		case c == '"':
			return i + 1
		case c < 0x20:
			return -1
		case c == '\\':
			i++
			if i >= len(body) {
				return -1
			}
			switch body[i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			case 'u':
				if i+4 >= len(body) {
					return -1
				}
				for k := 1; k <= 4; k++ {
					if !isHexDigit(body[i+k]) {
						return -1
					}
				}
				i += 4
			default:
				return -1
			}
		}
	}
	return -1
}

// skipJSONNumber 返回紧跟在 i 处数字之后的偏移，不合法时返回 -1。数字的格式：
// -?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?
func skipJSONNumber(body []byte, i int) int {
	if body[i] == '-' {
		i++
	}
	switch {
	case i < len(body) && body[i] == '0':
		i++
	case i < len(body) && body[i] >= '1' && body[i] <= '9':
		i = skipJSONDigits(body, i)
	default:
		return -1
	}
	if i < len(body) && body[i] == '.' {
		if i = skipJSONDigits(body, i+1); i < 0 {
			return -1
		}
	}
	if i < len(body) && (body[i] == 'e' || body[i] == 'E') {
		i++
		if i < len(body) && (body[i] == '+' || body[i] == '-') {
			i++
		}
		if i = skipJSONDigits(body, i); i < 0 {
			return -1
		}
	}
	return i
}

// numberFitsFloat64 判断一个合法数字能否通过 strconv.ParseFloat，encoding/json 也用
// 它解析数字。只有溢出才会失败；没有指数时，整数部分不超过 308 位的数字不会溢出。
func numberFitsFloat64(number []byte) bool {
	digits := bytes.TrimPrefix(number, []byte("-"))
	if !bytes.ContainsAny(digits, "eE") {
		if dot := bytes.IndexByte(digits, '.'); dot >= 0 {
			digits = digits[:dot]
		}
		if len(digits) <= 308 {
			return true
		}
	}
	_, err := strconv.ParseFloat(string(number), 64)
	return err == nil
}

// skipJSONDigits 跳过 i 处的一个或多个数字，返回之后的偏移；一个数字都没有时
// 返回 -1。
func skipJSONDigits(body []byte, i int) int {
	start := i
	for i < len(body) && body[i] >= '0' && body[i] <= '9' {
		i++
	}
	if i == start {
		return -1
	}
	return i
}

func skipJSONLiteral(body []byte, i int) int {
	for _, literal := range [...]string{"true", "false", "null"} {
		if len(body)-i >= len(literal) && string(body[i:i+len(literal)]) == literal {
			return i + len(literal)
		}
	}
	return -1
}

func skipJSONSpace(body []byte, i int) int {
	for i < len(body) && isJSONSpace(body[i]) {
		i++
	}
	return i
}

func isJSONSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// memberName 解码扫描时已校验的带引号名称。几乎所有名称都是纯 ASCII，直接照用。
func memberName(quoted []byte) string {
	raw := quoted[1 : len(quoted)-1]
	if bytes.IndexByte(raw, '\\') < 0 && utf8.Valid(raw) {
		return string(raw)
	}
	var name string
	if err := json.Unmarshal(quoted, &name); err != nil {
		return string(raw)
	}
	return name
}

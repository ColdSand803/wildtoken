package logbody

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
)

// Snapshot 是一份采集到的请求或响应。
//
// Meta 是快照去掉正文后的 JSON 对象，含 method、url 和 headers，或者 status 和
// headers。Body 是正文的原始字节，存储时可以直接切块，不用转义进 JSON。Body 为
// nil 表示快照里根本没有 body 键。
//
// 快照建好后不再修改：在几个渠道上重试过的请求，每一行记的都是同一份快照。
type Snapshot struct {
	Meta []byte
	Body *Body
}

// BodyBytes 是快照里采集到的正文在内存中占多少字节。
func (s *Snapshot) BodyBytes() int {
	if s == nil || s.Body == nil {
		return 0
	}
	return s.Body.capturedBytes()
}

// WithoutBody 返回一份副本，正文只留长度，和采集上限为 0 时一样。原快照不动，
// 因为别的行可能也在用它。
func (s *Snapshot) WithoutBody() *Snapshot {
	if s == nil || s.Body == nil || s.Body.Kind == KindOmitted {
		return s
	}
	return &Snapshot{Meta: s.Meta, Body: &Body{Kind: KindOmitted, Length: s.Body.Length}}
}

// JSON 按控制台读取的格式输出快照。
func (s *Snapshot) JSON() json.RawMessage {
	if s == nil {
		return nil
	}
	return Render(s.Meta, s.Body)
}

// Render 把元数据和正文拼成一个快照对象：
//
//	{"body":{"byte_length":5,"text":"hello"},"headers":{...},"method":"POST",...}
//
// 正文为 nil 时原样输出元数据。元数据的键都排在 "body" 之后，所以正文放在
// 最前面，和 encoding/json 的排法一致。
func Render(meta []byte, body *Body) json.RawMessage {
	if body == nil {
		return meta
	}
	encoded := renderBody(body)

	var out bytes.Buffer
	out.Grow(len(encoded) + len(meta) + 10)
	out.WriteString(`{"body":`)
	out.Write(encoded)
	if rest := bytes.TrimSpace(meta); len(rest) > 2 {
		out.WriteByte(',')
		out.Write(rest[1:])
	} else {
		out.WriteByte('}')
	}
	return out.Bytes()
}

// renderBody 把正文编码成控制台读取的格式：
//
//	{"byte_length":N,"text":"..."}
//	{"base64":"...","byte_length":N,"encoding":"base64"}
//	{"byte_length":N,"cleared":true}
//
// 只留了前缀时，再加上 "truncated":true。
func renderBody(body *Body) []byte {
	fields := map[string]any{"byte_length": body.Length}
	switch body.Kind {
	case KindText:
		fields["text"] = body.text()
	case KindBinary:
		fields["base64"] = base64.StdEncoding.EncodeToString(body.Data)
		fields["encoding"] = "base64"
	case KindOmitted:
		fields["cleared"] = true
	}
	if body.Truncated && body.Kind != KindOmitted {
		fields["truncated"] = true
	}
	// 字符串、数字和布尔值序列化不会失败。
	encoded, _ := json.Marshal(fields)
	return encoded
}

// clearedSnapshot 顶替已经解析不了的元数据。
const clearedSnapshot = `{"body":{"cleared":true}}`

// RenderCleared 输出正文已按保留条数策略清掉的快照：元数据保留，正文不管原来是
// 什么，都输出为 {"cleared":true}。
func RenderCleared(meta []byte) json.RawMessage {
	// JSON 的 null 能顺利解成 nil map，不报错；往里赋值却会 panic。
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(meta, &decoded); err != nil || decoded == nil {
		return json.RawMessage(clearedSnapshot)
	}
	decoded["body"] = json.RawMessage(`{"cleared":true}`)
	encoded, err := json.Marshal(decoded)
	if err != nil {
		return json.RawMessage(clearedSnapshot)
	}
	return encoded
}

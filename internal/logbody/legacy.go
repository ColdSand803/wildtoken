package logbody

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"reflect"
)

// FromLegacy 把整份存成 JSON 的快照拆成元数据和正文；正文切块存储之前，日志就是
// 整份存的。
//
// cleared 表示这一行的正文已按保留条数策略清掉，这样的快照只留元数据。
//
// 拆完会再拼回去核对：凡是与存下的 JSON 不相等的，比如旧版本的正文格式、这个包
// 不认识的字段，都整份原样当作元数据保存，输出仍和原来完全一样。verbatim 表示的
// 就是这种情况。
func FromLegacy(raw []byte, cleared bool) (snapshot *Snapshot, verbatim bool) {
	keep := &Snapshot{Meta: compact(raw)}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return keep, true
	}

	var body *Body
	if encoded, ok := fields["body"]; ok {
		delete(fields, "body")
		if !cleared {
			if body = legacyBody(encoded); body == nil {
				return keep, true
			}
		}
	}
	// 值为 RawMessage 的 map 序列化不会失败。
	meta, _ := json.Marshal(fields)
	split := &Snapshot{Meta: meta, Body: body}

	rendered := split.JSON()
	if cleared {
		rendered = RenderCleared(meta)
	}
	if !sameJSON(rendered, raw) {
		return keep, true
	}
	return split, false
}

// legacyBody 解析这个包会写出的几种正文格式，其他格式返回 nil。
func legacyBody(encoded json.RawMessage) *Body {
	var fields struct {
		Text       *string `json:"text"`
		Base64     *string `json:"base64"`
		Encoding   string  `json:"encoding"`
		ByteLength *int64  `json:"byte_length"`
		Truncated  bool    `json:"truncated"`
		Cleared    bool    `json:"cleared"`
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&fields); err != nil || fields.ByteLength == nil {
		return nil
	}

	body := &Body{Length: *fields.ByteLength, Truncated: fields.Truncated}
	switch {
	case fields.Cleared && fields.Text == nil && fields.Base64 == nil:
		body.Kind = KindOmitted
	case fields.Text != nil && fields.Base64 == nil && !fields.Cleared:
		body.Kind, body.Data = KindText, []byte(*fields.Text)
	case fields.Base64 != nil && fields.Text == nil && !fields.Cleared && fields.Encoding == "base64":
		data, err := base64.StdEncoding.DecodeString(*fields.Base64)
		if err != nil {
			return nil
		}
		body.Kind, body.Data = KindBinary, data
	default:
		return nil
	}
	return body
}

// sameJSON 按值比较两份 JSON 文档。
func sameJSON(a, b []byte) bool {
	var left, right any
	if json.Unmarshal(a, &left) != nil || json.Unmarshal(b, &right) != nil {
		return false
	}
	return reflect.DeepEqual(left, right)
}

// compact 去掉无意义的空白，让原样保存的快照尽量小。
func compact(raw []byte) []byte {
	var out bytes.Buffer
	if err := json.Compact(&out, raw); err != nil {
		return raw
	}
	return out.Bytes()
}

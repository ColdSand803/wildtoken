// Package imagestore 把生成的图片存成文件，请求日志只留路径，不留 base64。
//
// 图片生成的响应把每张图放在一段 base64 字符串里，常有 1–2 MiB。留在日志正文里，
// 它会超过正文上限，拦腰截断；几百个请求之内，正文清理又会把它清掉。挪成文件后，
// 日志保持很小，图片则一直留到目录自己的容量上限把它淘汰。
//
// 文件名是 128 位随机数，提供访问时不鉴权：控制台的 <img> 标签发不了管理员
// 请求头，没人猜得到的文件名就是访问控制。
package imagestore

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Marker 在日志正文里代替已存图片的 base64，后面跟访问它的 URL："b64_json":
// "@image:/images/2026-09-23/3f9c….png"。
const Marker = "@image:"

// URLPrefix 是路由器挂载 Handler 的路径。
const URLPrefix = "/images/"

// MaxCaptureBytes 限制代理为提取图片而保留的流式图片响应大小。放得下四张 4K
// PNG；超出后，末尾照旧截断再记日志。
const MaxCaptureBytes = 64 << 20

// Store 把图片写到 dir 下。*Store 为 nil 也有效，什么都不做，没有配置存储时
// 调用方不用另加判断。
type Store struct {
	dir string
	// enabled 每次调用都重新读：运行时设置可以不重启就关掉保存。
	enabled func() bool
	now     func() time.Time
	// mu 防止 Enforce 删掉并发的 save 正要写入的日期目录。
	mu sync.Mutex
}

// New 返回以 dir 为根目录的 Store。enabled 判断是否开启保存。
func New(dir string, enabled func() bool) *Store {
	return &Store{dir: dir, enabled: enabled, now: time.Now}
}

// Dir 返回写入文件的目录。
func (s *Store) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

// Enabled 判断新图片是否会保存。
func (s *Store) Enabled() bool {
	return s != nil && s.dir != "" && s.enabled()
}

// Rewrite 保存响应正文里的每张 "b64_json" 图片，返回的正文里它们都换成了 Marker
// 加 URL。支持普通 JSON 正文，以及由 JSON 事件组成的 SSE 流。
//
// 处理不了的原样返回：不是 JSON 的正文、被截断的正文、解码或写入失败的图片。
// 丢了文件也绝不能丢日志。
func (s *Store) Rewrite(body []byte) []byte {
	if !s.Enabled() || !bytes.Contains(body, []byte(`"b64_json"`)) {
		return body
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		if rewritten, ok := s.rewriteJSON(trimmed); ok {
			return rewritten
		}
		return body
	}
	return s.rewriteSSE(body)
}

// rewriteSSE 逐行改写 "data:" 行，其他行原样通过。
func (s *Store) rewriteSSE(body []byte) []byte {
	lines := bytes.Split(body, []byte("\n"))
	changed := false
	for index, line := range lines {
		payload, found := bytes.CutPrefix(bytes.TrimRight(line, "\r"), []byte("data:"))
		if !found || !bytes.Contains(payload, []byte(`"b64_json"`)) {
			continue
		}
		rewritten, ok := s.rewriteJSON(bytes.TrimSpace(payload))
		if !ok {
			continue
		}
		lines[index] = append([]byte("data: "), rewritten...)
		changed = true
	}
	if !changed {
		return body
	}
	return bytes.Join(lines, []byte("\n"))
}

// rewriteJSON 解码一个 JSON 文档，把其中的图片换成标记，再编码回去。什么都没存
// 时 ok 为 false。
func (s *Store) rewriteJSON(document []byte) ([]byte, bool) {
	decoder := json.NewDecoder(bytes.NewReader(document))
	// 数字保持原来的写法；float64 会舍入较大的 id 和时间戳。
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}

	saved := 0
	s.walk(value, &saved)
	if saved == 0 {
		return nil, false
	}

	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	// 改写后的提示词里若有 "<"，日志里应当照原样显示。
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, false
	}
	return bytes.TrimRight(out.Bytes(), "\n"), true
}

func (s *Store) walk(value any, saved *int) {
	switch node := value.(type) {
	case map[string]any:
		for key, child := range node {
			if encoded, ok := child.(string); ok && key == "b64_json" && encoded != "" &&
				!strings.HasPrefix(encoded, Marker) {
				if url, err := s.save(encoded); err == nil {
					node[key] = Marker + url
					*saved++
				} else {
					slog.Warn("could not save a generated image; the log keeps its base64", "error", err)
				}
				continue
			}
			s.walk(child, saved)
		}
	case []any:
		for _, child := range node {
			s.walk(child, saved)
		}
	}
}

// save 解码一张图片，写到 dir/<date>/<random>.<ext>，返回访问它的 URL。
func (s *Store) save(encoded string) (string, error) {
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}

	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	day := s.now().Format(time.DateOnly)
	name := hex.EncodeToString(random[:]) + "." + extension(data)

	s.mu.Lock()
	defer s.mu.Unlock()

	folder := filepath.Join(s.dir, day)
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return "", err
	}
	// 先用临时名写入再改名，文件服务不会给出半张图片，崩溃也不会以正式名字留下
	// 残缺的文件。
	final := filepath.Join(folder, name)
	temporary := final + ".tmp"
	if err := os.WriteFile(temporary, data, 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(temporary, final); err != nil {
		os.Remove(temporary)
		return "", err
	}
	return URLPrefix + day + "/" + name, nil
}

// extension 按内容给文件定扩展名，只认四种位图格式。认不出的存成 .bin，里面
// 可能是带脚本的 HTML 或 SVG，所以 Handler 把它当下载发，并加上 sandbox。
func extension(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return "png"
	case bytes.HasPrefix(data, []byte("\xff\xd8\xff")):
		return "jpg"
	case len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		return "webp"
	case bytes.HasPrefix(data, []byte("GIF8")):
		return "gif"
	default:
		return "bin"
	}
}

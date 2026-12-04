package proxy

import (
	"bytes"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/liguangsheng/wildtoken/internal/logbody"
)

const (
	segmentedBodyMinBytes = 64 << 10
	segmentedBodyMaxEdits = 64
)

type replayBody struct {
	data   []byte
	parts  []bodyPart
	size   int
	edited bool
}

type bodyPart struct {
	data []byte
	// start is its offset in the upload, or -1 for a replacement.
	start int
}

func makeReplayBody(raw []byte, edits []jsonEdit) replayBody {
	if len(edits) == 0 || len(raw) < segmentedBodyMinBytes ||
		len(edits) > segmentedBodyMaxEdits || !utf8.Valid(raw) {
		return replayBody{data: applyEdits(raw, edits), edited: len(edits) != 0}
	}
	size := sortEdits(raw, edits)
	parts := make([]bodyPart, 0, 2*len(edits)+1)
	last := 0
	for _, edit := range edits {
		if last < edit.start {
			parts = append(parts, bodyPart{raw[last:edit.start], last})
		}
		if len(edit.text) > 0 {
			parts = append(parts, bodyPart{edit.text, -1})
		}
		last = edit.end
	}
	if last < len(raw) {
		parts = append(parts, bodyPart{raw[last:], last})
	}
	return replayBody{parts: parts, size: size}
}

// bytes is for consumers that still need a contiguous body, such as the
// prompt estimator on disconnect.
func (b replayBody) bytes() []byte {
	if b.parts == nil {
		return b.data
	}
	out := make([]byte, 0, b.size)
	for _, part := range b.parts {
		out = append(out, part.data...)
	}
	return out
}

// The transport may keep the request until the response ends. Once Do
// returns, retain the upload for usage estimation only, not for replay.
type uploadReplay struct {
	body atomic.Pointer[replayBody]
}

func (r *uploadReplay) open() (io.ReadCloser, error) {
	body := r.body.Load()
	if body == nil {
		return nil, http.ErrBodyReadAfterClose
	}
	parts := body.parts
	if parts == nil {
		parts = []bodyPart{{data: body.data}}
	}
	return &bodyPartReader{parts: parts}, nil
}

type bodyPartReader struct {
	mu     sync.Mutex // Close may run while the transport is reading.
	parts  []bodyPart
	offset int
}

func (r *bodyPartReader) Read(out []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.parts) == 0 {
		return 0, io.EOF
	}
	n := 0
	for n < len(out) && len(r.parts) > 0 {
		part := r.parts[0].data
		read := copy(out[n:], part[r.offset:])
		n += read
		r.offset += read
		if r.offset == len(part) {
			r.parts, r.offset = r.parts[1:], 0
		}
	}
	if len(r.parts) == 0 {
		r.parts = nil
	}
	return n, nil
}

func (r *bodyPartReader) Close() error {
	r.mu.Lock()
	r.parts = nil
	r.mu.Unlock()
	return nil
}

func captureRequestBody(data []byte, budget int) *logbody.Body {
	if data == nil {
		return nil
	}
	return logbody.CaptureBody(data, budget, len(data))
}

func (b replayBody) capturePair(raw []byte, budget int) (*logbody.Body, *logbody.Body) {
	if b.parts == nil {
		original := captureRequestBody(raw, budget)
		if !b.edited {
			return original, original
		}
		return original, captureRequestBody(b.data, budget)
	}
	if budget == 0 {
		return logbody.CaptureBody(nil, 0, len(raw)), logbody.CaptureBody(nil, 0, b.size)
	}

	// Share the logged prefix, never the rest of the upload it came from.
	prefix := textPrefix(raw, budget)
	if len(prefix) < len(raw) {
		prefix = bytes.Clone(prefix)
	}
	original := &logbody.Body{
		Kind: logbody.KindText, Data: prefix, Length: int64(len(raw)), Truncated: len(prefix) < len(raw),
	}
	parts := make([][]byte, 0, len(b.parts)+1)
	remaining := budget
	for _, part := range b.parts {
		kept := textPrefix(part.data, remaining)
		if len(kept) == 0 {
			break
		}
		remaining -= len(kept)
		partial := len(kept) < len(part.data)
		if part.start >= 0 && part.start < len(prefix) {
			shared := min(len(kept), len(prefix)-part.start)
			parts = append(parts, prefix[part.start:part.start+shared])
			kept = kept[shared:]
		}
		if len(kept) != 0 {
			parts = append(parts, bytes.Clone(kept))
		}
		if partial || remaining == 0 {
			break
		}
	}
	return original, logbody.TextBodyFromParts(parts, b.size)
}

func textPrefix(validUTF8 []byte, maxBytes int) []byte {
	end := min(len(validUTF8), maxBytes)
	for end > 0 && end < len(validUTF8) && !utf8.RuneStart(validUTF8[end]) {
		end--
	}
	return validUTF8[:end]
}

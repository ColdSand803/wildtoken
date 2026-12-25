package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/liguangsheng/wildtoken/internal/apperr"
	"github.com/liguangsheng/wildtoken/internal/logbody"
)

const (
	// lookupBatchSize bounds the ids or hashes one IN list carries, well under
	// SQLite's limit on bound parameters.
	lookupBatchSize = 500
	// collectBatchSize 是一个回收事务最多删几条，让写锁只短暂占用。
	collectBatchSize = 1000
	// collectBatchPause 隔开相邻的回收事务。写者发现锁被占，最多隔 100 毫秒
	// 重试一次，几乎碰不上提交和下一个 BEGIN 之间的空档；事务背靠背的话，它会
	// 一直等到 busy_timeout 超时。停得更久，等着的写者至少能赶上一次空闲。
	collectBatchPause = 150 * time.Millisecond
)

// placeholders returns "?, ?, ?" for n parameters.
func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

func valuesRows(columns, rows int) string {
	return strings.TrimSuffix(strings.Repeat("("+placeholders(columns)+"), ", rows), ", ")
}

// PackNewChunks compresses the chunks of a batch that are not stored yet.
//
// It runs before the write transaction, so the transaction only inserts bytes
// that are ready rather than compressing while holding the write lock. The
// lookup is only a hint: a chunk collected after it is compressed and stored
// again inside the transaction, and one stored meanwhile is simply found.
func PackNewChunks(ctx context.Context, q Queryer, chunks []*logbody.Chunk) error {
	for start := 0; start < len(chunks); start += lookupBatchSize {
		group := chunks[start:min(start+lookupBatchSize, len(chunks))]
		args := make([]any, len(group))
		for i, c := range group {
			args[i] = c.Hash[:]
		}
		rows, err := q.QueryContext(ctx,
			"SELECT hash FROM log_chunks WHERE hash IN ("+placeholders(len(group))+")", args...)
		if err != nil {
			return apperr.Database(err)
		}
		stored := map[logbody.Hash]bool{}
		for rows.Next() {
			var hash []byte
			if err := rows.Scan(&hash); err != nil {
				rows.Close()
				return apperr.Database(err)
			}
			stored[logbody.Hash(hash)] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return apperr.Database(err)
		}
		for _, c := range group {
			if !stored[c.Hash] {
				c.Pack()
			}
		}
	}
	return nil
}

// PayloadStore writes log snapshots inside one write transaction. It remembers
// the ids it resolved, so the rows of a batch look each metadata value and
// chunk up once.
type PayloadStore struct {
	tx          *sql.Tx
	metas       map[logbody.Hash]int64
	chunks      map[logbody.Hash]int64
	insertChunk *sql.Stmt
	pending     []pendingPayload
}

type pendingPayload struct {
	logID   int64
	metaIDs [logbody.SlotCount]any
	cleared bool
	record  []byte
}

func NewPayloadStore(tx *sql.Tx) *PayloadStore {
	return &PayloadStore{tx: tx, metas: map[logbody.Hash]int64{}, chunks: map[logbody.Hash]int64{}}
}

// Close releases the statement the store prepared.
func (s *PayloadStore) Close() {
	if s.insertChunk != nil {
		s.insertChunk.Close()
	}
}

// Store writes one log row's snapshots. cleared keeps only their metadata, as
// for a row whose bodies the keep-count policy has already dropped.
func (s *PayloadStore) Store(ctx context.Context, logID int64, p *logbody.Prepared, cleared bool) error {
	if err := s.Stage(ctx, logID, p, cleared); err != nil {
		return err
	}
	return s.Flush(ctx)
}

// Stage resolves the snapshot metadata and body chunks. Flush writes their
// references together once the batch's log IDs are known.
func (s *PayloadStore) Stage(ctx context.Context, logID int64, p *logbody.Prepared, cleared bool) error {
	pending := pendingPayload{logID: logID, cleared: cleared}
	present := false
	for i := range p {
		if p[i].Snapshot == nil {
			continue
		}
		id, err := s.metaID(ctx, p[i].MetaHash, p[i].Snapshot.Meta)
		if err != nil {
			return err
		}
		pending.metaIDs[i] = id
		present = true
	}
	if !present {
		return nil
	}

	if !cleared {
		if err := s.resolveChunks(ctx, p); err != nil {
			return err
		}
		record := p.Record(func(c *logbody.Chunk) int64 { return s.chunks[c.Hash] })
		if !record.Empty() {
			pending.record = logbody.AppendRecord(nil, &record)
		}
	}

	s.pending = append(s.pending, pending)
	return nil
}

// Flush bulk-inserts the references staged in this transaction.
func (s *PayloadStore) Flush(ctx context.Context) error {
	const batchSize = 128
	for start := 0; start < len(s.pending); start += batchSize {
		batch := s.pending[start:min(start+batchSize, len(s.pending))]
		metas := make([]any, 0, 6*len(batch))
		bodies := make([]any, 0, 2*len(batch))
		for _, row := range batch {
			metas = append(metas, row.logID)
			metas = append(metas, row.metaIDs[:]...)
			metas = append(metas, boolToInt64(row.cleared))
			if row.record != nil {
				bodies = append(bodies, row.logID, row.record)
			}
		}
		_, err := s.tx.ExecContext(ctx, `INSERT INTO request_log_snapshots
        (request_log_id, downstream_request_meta, upstream_request_meta,
         upstream_response_meta, downstream_response_meta, bodies_cleared)
	VALUES `+valuesRows(6, len(batch)), metas...)
		if err != nil {
			return apperr.Database(err)
		}
		if len(bodies) > 0 {
			_, err := s.tx.ExecContext(ctx, "INSERT INTO request_log_bodies (request_log_id, record) VALUES "+
				valuesRows(2, len(bodies)/2), bodies...)
			if err != nil {
				return apperr.Database(err)
			}
		}
	}
	s.pending = nil
	return nil
}

// metaID finds or stores one metadata value.
func (s *PayloadStore) metaID(ctx context.Context, hash logbody.Hash, meta []byte) (int64, error) {
	if id, ok := s.metas[hash]; ok {
		return id, nil
	}
	var id int64
	err := s.tx.QueryRowContext(ctx, "SELECT id FROM log_metas WHERE hash = ?", hash[:]).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		codec, packed := logbody.Pack(meta)
		err = s.tx.QueryRowContext(ctx,
			"INSERT INTO log_metas (hash, size, codec, data) VALUES (?, ?, ?, ?) RETURNING id",
			hash[:], len(meta), codec, packed).Scan(&id)
	}
	if err != nil {
		return 0, apperr.Database(err)
	}
	s.metas[hash] = id
	return id, nil
}

// resolveChunks finds or stores every chunk of a row. Inside the transaction
// the lookup is authoritative: a chunk the pre-transaction lookup saw may have
// been collected since, and is stored again here.
func (s *PayloadStore) resolveChunks(ctx context.Context, p *logbody.Prepared) error {
	var missing []*logbody.Chunk
	queued := map[logbody.Hash]bool{}
	for i := range p {
		for _, c := range p[i].Chunks {
			if _, ok := s.chunks[c.Hash]; ok || queued[c.Hash] {
				continue
			}
			queued[c.Hash] = true
			missing = append(missing, c)
		}
	}

	for start := 0; start < len(missing); start += lookupBatchSize {
		group := missing[start:min(start+lookupBatchSize, len(missing))]
		args := make([]any, len(group))
		for i, c := range group {
			args[i] = c.Hash[:]
		}
		rows, err := s.tx.QueryContext(ctx,
			"SELECT id, hash FROM log_chunks WHERE hash IN ("+placeholders(len(group))+")", args...)
		if err != nil {
			return apperr.Database(err)
		}
		for rows.Next() {
			var id int64
			var hash []byte
			if err := rows.Scan(&id, &hash); err != nil {
				rows.Close()
				return apperr.Database(err)
			}
			s.chunks[logbody.Hash(hash)] = id
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return apperr.Database(err)
		}
	}

	for _, c := range missing {
		if _, ok := s.chunks[c.Hash]; ok {
			continue
		}
		if s.insertChunk == nil {
			statement, err := s.tx.PrepareContext(ctx,
				"INSERT INTO log_chunks (hash, size, codec, data) VALUES (?, ?, ?, ?) RETURNING id")
			if err != nil {
				return apperr.Database(err)
			}
			s.insertChunk = statement
		}
		// Packed already unless the lookup before the transaction found it.
		c.Pack()
		var id int64
		if err := s.insertChunk.QueryRowContext(ctx, c.Hash[:], len(c.Data), c.Codec, c.Packed).
			Scan(&id); err != nil {
			return apperr.Database(err)
		}
		s.chunks[c.Hash] = id
	}
	return nil
}

// storedBlob is a metadata value or a chunk as read back, not yet decoded.
type storedBlob struct {
	hash  []byte
	size  int
	codec logbody.Codec
	data  []byte
}

// decode inflates a stored value and checks it is the one that was stored.
// Raw DEFLATE carries no checksum, so the content hash is what catches damage.
func (b storedBlob) decode() ([]byte, error) {
	data, err := logbody.Unpack(b.codec, b.data, b.size)
	if err != nil {
		return nil, err
	}
	if sum := logbody.Sum(data); string(sum[:]) != string(b.hash) {
		return nil, logbody.ErrCorrupt
	}
	return data, nil
}

// loadLogSnapshots reads and renders the given snapshots of one log row. found
// is false when the log does not exist; a snapshot the row never had is nil.
//
// Everything is read in one snapshot of the database, so a body cleared and
// collected meanwhile is seen either whole or not at all. The decoding happens
// after that snapshot ends, so a large body does not hold a connection.
func loadLogSnapshots(ctx context.Context, database *sql.DB, logID int64,
	slots ...int) (out [logbody.SlotCount]json.RawMessage, found bool, err error) {
	tx, err := database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, false, apperr.Database(err)
	}
	defer tx.Rollback()

	var metaIDs [logbody.SlotCount]sql.NullInt64
	var cleared sql.NullInt64
	var encoded []byte
	err = tx.QueryRowContext(ctx, `SELECT s.downstream_request_meta, s.upstream_request_meta,
              s.upstream_response_meta, s.downstream_response_meta,
              s.bodies_cleared, b.record
       FROM request_logs AS l
       LEFT JOIN request_log_snapshots AS s ON s.request_log_id = l.id
       LEFT JOIN request_log_bodies AS b ON b.request_log_id = l.id
       WHERE l.id = ?`, logID).
		Scan(&metaIDs[0], &metaIDs[1], &metaIDs[2], &metaIDs[3], &cleared, &encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil {
		return out, false, apperr.Database(err)
	}
	bodiesCleared := cleared.Int64 != 0

	var record logbody.Record
	if encoded != nil && !bodiesCleared {
		if record, err = logbody.DecodeRecord(encoded); err != nil {
			// The bodies are lost, but their metadata still reads.
			slog.Warn("a stored log body record does not decode", "log_id", logID, "error", err)
			bodiesCleared = true
		}
	}

	var wantMetas, wantChunks []int64
	for _, slot := range slots {
		if !metaIDs[slot].Valid {
			continue
		}
		wantMetas = append(wantMetas, metaIDs[slot].Int64)
		if !bodiesCleared {
			wantChunks = append(wantChunks, record[slot].Chunks...)
		}
	}
	metas, err := readBlobs(ctx, tx, "log_metas", wantMetas)
	if err != nil {
		return out, false, err
	}
	chunks, err := readBlobs(ctx, tx, "log_chunks", wantChunks)
	if err != nil {
		return out, false, err
	}
	tx.Rollback()

	for _, slot := range slots {
		if !metaIDs[slot].Valid {
			continue
		}
		stored, ok := metas[metaIDs[slot].Int64]
		if !ok {
			slog.Warn("a log snapshot names metadata that is not stored", "log_id", logID, "slot", slot)
			continue
		}
		meta, err := stored.decode()
		if err != nil {
			slog.Warn("stored log metadata is damaged", "log_id", logID, "slot", slot, "error", err)
			continue
		}
		if bodiesCleared {
			out[slot] = logbody.RenderCleared(meta)
			continue
		}
		body, err := assembleBody(&record[slot], chunks)
		if err != nil {
			slog.Warn("a stored log body is incomplete", "log_id", logID, "slot", slot, "error", err)
			out[slot] = logbody.RenderCleared(meta)
			continue
		}
		out[slot] = logbody.Render(meta, body)
	}
	return out, true, nil
}

// readBlobs reads stored values by id from log_metas or log_chunks.
func readBlobs(ctx context.Context, q Queryer, table string, ids []int64) (map[int64]storedBlob, error) {
	blobs := make(map[int64]storedBlob, len(ids))
	unique := make([]any, 0, len(ids))
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	for start := 0; start < len(unique); start += lookupBatchSize {
		group := unique[start:min(start+lookupBatchSize, len(unique))]
		rows, err := q.QueryContext(ctx, fmt.Sprintf(
			"SELECT id, hash, size, codec, data FROM %s WHERE id IN (%s)", table, placeholders(len(group))),
			group...)
		if err != nil {
			return nil, apperr.Database(err)
		}
		for rows.Next() {
			var id int64
			var blob storedBlob
			if err := rows.Scan(&id, &blob.hash, &blob.size, &blob.codec, &blob.data); err != nil {
				rows.Close()
				return nil, apperr.Database(err)
			}
			blobs[id] = blob
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, apperr.Database(err)
		}
	}
	return blobs, nil
}

// assembleBody rebuilds a slot's body from its chunks, or nil for a slot
// without one. A missing or damaged chunk is an error rather than a gap: a body
// with a hole in it would read as the real one.
func assembleBody(slot *logbody.SlotBody, chunks map[int64]storedBlob) (*logbody.Body, error) {
	switch slot.Kind {
	case logbody.KindNone:
		return nil, nil
	case logbody.KindOmitted:
		return &logbody.Body{Kind: logbody.KindOmitted, Length: slot.Length}, nil
	}

	data := make([]byte, 0, slot.Captured)
	for i, id := range slot.Chunks {
		stored, ok := chunks[id]
		if !ok {
			return nil, fmt.Errorf("chunk %d of %d is missing", i+1, len(slot.Chunks))
		}
		part, err := stored.decode()
		if err != nil {
			return nil, fmt.Errorf("chunk %d of %d: %w", i+1, len(slot.Chunks), err)
		}
		data = append(data, part...)
	}
	if int64(len(data)) != slot.Captured {
		return nil, fmt.Errorf("chunks hold %d bytes, the record says %d", len(data), slot.Captured)
	}
	return &logbody.Body{Kind: slot.Kind, Data: data, Length: slot.Length, Truncated: slot.Truncated}, nil
}

// CollectLogChunks 删掉没有正文再用到的块，返回删了几块。
func CollectLogChunks(ctx context.Context, database *sql.DB) (int64, error) {
	return chunkCollector.collect(ctx, database)
}

// CollectLogMetas 删掉没有快照再引用的元数据，返回删了几条。快照行只随日志一起
// 删，所以要排在删过期日志之后。
func CollectLogMetas(ctx context.Context, database *sql.DB) (int64, error) {
	return metaCollector.collect(ctx, database)
}

// idMarks 记下表里哪些 id 还有日志引用，一个 id 占一位。
type idMarks []uint64

func newIDMarks(highest int64) idMarks { return make(idMarks, highest/64+1) }

// set 标记 id。超出末尾的是查找之后才存的，本来就不在待删之列，不用标。
func (m idMarks) set(id int64) {
	if word := id / 64; word < int64(len(m)) {
		m[word] |= 1 << (uint64(id) % 64)
	}
}

func (m idMarks) has(id int64) bool { return m[id/64]&(1<<(uint64(id)%64)) != 0 }

// collector 从「相同的值只存一份」的表里删掉没有日志再引用的值。正文块和元数据用
// 同一套做法，只差引用记在哪里。
type collector struct {
	// table 是存值的表：id 为 AUTOINCREMENT，hash 为 UNIQUE。
	table string
	// mark 标出 id 大于 after 的日志引用了哪些值，返回读到的最大日志 id；
	// 一条都没有时返回 after。
	mark func(ctx context.Context, tx *sql.Tx, after int64, marks idMarks) (int64, error)
}

var (
	chunkCollector = collector{table: "log_chunks", mark: markListedChunks}
	metaCollector  = collector{table: "log_metas", mark: markNamedMetas}
)

// markListedChunks 标出正文记录里列的块。
func markListedChunks(ctx context.Context, tx *sql.Tx, after int64, marks idMarks) (int64, error) {
	rows, err := tx.QueryContext(ctx,
		"SELECT request_log_id, record FROM request_log_bodies WHERE request_log_id > ? ORDER BY request_log_id",
		after)
	if err != nil {
		return after, apperr.Database(err)
	}
	defer rows.Close()

	last := after
	for rows.Next() {
		var encoded []byte
		if err := rows.Scan(&last, &encoded); err != nil {
			return after, apperr.Database(err)
		}
		// 解不开的记录不知道列了哪些块，它清掉之前什么都不能回收。
		record, err := logbody.DecodeRecord(encoded)
		if err != nil {
			return after, fmt.Errorf("log %d body record: %w", last, err)
		}
		for i := range record {
			for _, id := range record[i].Chunks {
				marks.set(id)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return after, apperr.Database(err)
	}
	return last, nil
}

// markNamedMetas 标出快照行引用的元数据，四个位置都算。
func markNamedMetas(ctx context.Context, tx *sql.Tx, after int64, marks idMarks) (int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT request_log_id, downstream_request_meta,
              upstream_request_meta, upstream_response_meta, downstream_response_meta
       FROM request_log_snapshots WHERE request_log_id > ? ORDER BY request_log_id`, after)
	if err != nil {
		return after, apperr.Database(err)
	}
	defer rows.Close()

	last := after
	for rows.Next() {
		var metas [logbody.SlotCount]sql.NullInt64
		if err := rows.Scan(&last, &metas[0], &metas[1], &metas[2], &metas[3]); err != nil {
			return after, apperr.Database(err)
		}
		for _, id := range metas {
			if id.Valid {
				marks.set(id.Int64)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return after, apperr.Database(err)
	}
	return last, nil
}

// afterCollectorLook 在查找和删除之间调用，测试用它在这个空档里插一次写入。
var afterCollectorLook func()

// duringCollectorSweep 在每个删除事务里调用，测试用它把锁占得久一点。
var duringCollectorSweep func()

// collect 删掉没有日志引用的值，返回删了几条。
//
// 先在一个只读快照里标出日志引用的 id，没标上的就是待删的；再分小批删，每批一个
// 短的写事务，中间停一下。每批删之前，先补标快照之后新写的日志引用了什么。
//
// 只补标新日志就够了：写事务互不重叠，引用随日志一起写入、之后不改，日志 id 只增
// 不减，所以快照之后新出现的引用都在 id 更大的日志上。快照之后才存的值不在待删之
// 列。因此删的那一刻，一定没有日志在用它。
//
// 写事务里不读这张表，没有可删的就不开写事务。原先在写事务里边找边删，要把整张表
// 读一遍，正文块几 GB、元数据几百 MB，写锁一占就是一两分钟，期间别的写入都以
// SQLITE_BUSY 失败，请求日志随之丢失。
func (c collector) collect(ctx context.Context, database *sql.DB) (int64, error) {
	look, err := c.look(ctx, database)
	if err != nil || len(look.unused) == 0 {
		return 0, err
	}
	if afterCollectorLook != nil {
		afterCollectorLook()
	}

	var deleted int64
	lastLog := look.lastLog
	for start := 0; start < len(look.unused); start += collectBatchSize {
		if start > 0 {
			select {
			case <-ctx.Done():
				return deleted, ctx.Err()
			case <-time.After(collectBatchPause):
			}
		}
		batch := look.unused[start:min(start+collectBatchSize, len(look.unused))]
		n, seen, err := c.sweep(ctx, database, look.marks, lastLog, batch)
		deleted += n
		if err != nil {
			return deleted, err
		}
		lastLog = seen
	}
	return deleted, nil
}

// collectorLook 是查找阶段在快照里读到的结果。
type collectorLook struct {
	marks idMarks
	// lastLog 和 lastValue 是当时已发出的最大日志 id 和值 id，取自
	// sqlite_sequence，之后插入的行一定更大。
	lastLog, lastValue int64
	// unused 是没有日志引用的值的 id，升序。
	unused []int64
}

// selectIDs 列出全部 id。查询走 UNIQUE(hash) 索引，每条只有 id 和 32 字节的
// hash，一共几十 MB；读表本身则要连数据一起读。
func (c collector) selectIDs() string { return "SELECT id FROM " + c.table }

// look 在一个快照里读完全部引用和全部 id。
func (c collector) look(ctx context.Context, database *sql.DB) (collectorLook, error) {
	tx, err := database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return collectorLook{}, apperr.Database(err)
	}
	defer tx.Rollback()

	var look collectorLook
	if err := tx.QueryRowContext(ctx, `SELECT
            COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'request_logs'), 0),
            COALESCE((SELECT seq FROM sqlite_sequence WHERE name = ?), 0)`, c.table).
		Scan(&look.lastLog, &look.lastValue); err != nil {
		return collectorLook{}, apperr.Database(err)
	}
	look.marks = newIDMarks(look.lastValue)
	if _, err := c.mark(ctx, tx, 0, look.marks); err != nil {
		return collectorLook{}, err
	}

	ids, err := tx.QueryContext(ctx, c.selectIDs())
	if err != nil {
		return collectorLook{}, apperr.Database(err)
	}
	defer ids.Close()
	for ids.Next() {
		var id int64
		if err := ids.Scan(&id); err != nil {
			return collectorLook{}, apperr.Database(err)
		}
		// 快照里不会有大于 lastValue 的 id，这里再判断一次，保证 has 不越界。
		if id <= look.lastValue && !look.marks.has(id) {
			look.unused = append(look.unused, id)
		}
	}
	if err := ids.Err(); err != nil {
		return collectorLook{}, apperr.Database(err)
	}
	// 按 id 排，一批删的是相邻的行。
	slices.Sort(look.unused)
	return look, nil
}

// sweep 在一个写事务里补标 lastLog 之后的日志，再删掉 batch 里仍没人引用的值。
// 返回删了几条，以及补标到的最大日志 id。
func (c collector) sweep(ctx context.Context, database *sql.DB, marks idMarks,
	lastLog int64, batch []int64) (int64, int64, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return 0, lastLog, apperr.Database(err)
	}
	defer tx.Rollback()

	seen, err := c.mark(ctx, tx, lastLog, marks)
	if err != nil {
		return 0, lastLog, err
	}

	doomed := make([]any, 0, len(batch))
	for _, id := range batch {
		if !marks.has(id) {
			doomed = append(doomed, id)
		}
	}
	var deleted int64
	for start := 0; start < len(doomed); start += lookupBatchSize {
		group := doomed[start:min(start+lookupBatchSize, len(doomed))]
		result, err := tx.ExecContext(ctx,
			"DELETE FROM "+c.table+" WHERE id IN ("+placeholders(len(group))+")", group...)
		if err != nil {
			return 0, lastLog, apperr.Database(err)
		}
		n, err := result.RowsAffected()
		if err != nil {
			return 0, lastLog, apperr.Database(err)
		}
		deleted += n
	}
	if duringCollectorSweep != nil {
		duringCollectorSweep()
	}
	if err := tx.Commit(); err != nil {
		return 0, lastLog, apperr.Database(err)
	}
	return deleted, seen, nil
}

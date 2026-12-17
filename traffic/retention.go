package traffic

import (
	"context"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// RetentionPolicy bounds what the traffic index keeps over months of running.
//
// The store records everything that passes through the recording proxy, and on a
// long sweep the bulk of it is not evidence at all: DNS-over-HTTPS lookups,
// OAST callbacks, egress-IP checks, source-mirror fetches. Two outcomes matter —
// a task's own hosts must stay reviewable while the task lives, and the data
// directory must never grow without a ceiling on a box where PostgreSQL shares
// the same disk.
//
// Zero values keep the previous behaviour (record and keep everything), so an
// install that never touches these settings is unaffected.
type RetentionPolicy struct {
	// Days prunes exchanges on hosts that no task owns, once they are older than
	// this. Hosts owned by a task are left to the task deletion path.
	Days int
	// MaxBytes caps index + blob bytes. When exceeded, the oldest unowned
	// exchanges go first; owned ones are only touched when nothing else is left.
	MaxBytes int64
	// HeadOnly hosts store headers and lengths but no body: resolvers and public
	// infrastructure whose bodies carry no evidence yet dominate the trigram index.
	HeadOnly []string
	// Skip hosts are not recorded at all.
	Skip []string
}

// retentionState is the immutable snapshot read on the hot recording path.
type retentionState struct {
	pol      RetentionPolicy
	headOnly map[string]struct{}
	skip     map[string]struct{}
}

func hostSet(list []string) map[string]struct{} {
	if len(list) == 0 {
		return nil
	}
	m := make(map[string]struct{}, len(list))
	for _, h := range list {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			m[h] = struct{}{}
		}
	}
	return m
}

func newRetentionState(p RetentionPolicy) *retentionState {
	return &retentionState{
		pol:      p,
		headOnly: hostSet(p.HeadOnly),
		skip:     hostSet(p.Skip),
	}
}

func (s *retentionState) skipHost(host string) bool {
	if s == nil || len(s.skip) == 0 {
		return false
	}
	_, ok := s.skip[strings.ToLower(host)]
	return ok
}

func (s *retentionState) headOnlyHost(host string) bool {
	if s == nil || len(s.headOnly) == 0 {
		return false
	}
	_, ok := s.headOnly[strings.ToLower(host)]
	return ok
}

// SetRetention installs a policy. Safe to call while recording.
func (t *Traffic) SetRetention(p RetentionPolicy) {
	if p.Days < 0 {
		p.Days = 0
	}
	if p.MaxBytes < 0 {
		p.MaxBytes = 0
	}
	t.retention.Store(newRetentionState(p))
}

// Retention returns the installed policy.
func (t *Traffic) Retention() RetentionPolicy {
	if st := t.retention.Load(); st != nil {
		return st.pol
	}
	return RetentionPolicy{}
}

// RetentionStats describes what the store currently holds.
type RetentionStats struct {
	WALBytes int64 `json:"wal_bytes"`
	FreeBytes int64 `json:"free_bytes"`
	UsedPageBytes int64 `json:"used_page_bytes"`
	Exchanges  int64           `json:"exchanges"`
	OldestUnix int64           `json:"oldest_ts"`
	IndexBytes int64           `json:"index_bytes"`
	BlobBytes  int64           `json:"blob_bytes"`
	TotalBytes int64           `json:"total_bytes"`
	Policy     RetentionPolicy `json:"policy"`
}

// Stats reports the store's footprint and the policy in force.
func (t *Traffic) Stats(ctx context.Context) (RetentionStats, error) {
	var st RetentionStats
	st.Policy = t.Retention()
	if err := t.db.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(MIN(ts),0) FROM exchanges`).Scan(&st.Exchanges, &st.OldestUnix); err != nil {
		return st, err
	}
	st.IndexBytes = t.indexBytes()
	if info, err := os.Stat(filepath.Join(t.dir, "_index", "index.sqlite-wal")); err == nil {
		st.WALBytes = info.Size()
	}
	st.UsedPageBytes, st.FreeBytes, _ = t.pageUsage(ctx)
	st.BlobBytes = t.blobBytes()
	st.TotalBytes = st.IndexBytes + st.BlobBytes
	return st, nil
}

// Page usage excludes reusable pages and the WAL, which may remain allocated
// even after a successful checkpoint. Physical occupancy stays visible in Stats.
func (t *Traffic) pageUsage(ctx context.Context) (int64, int64, error) {
	var pages, free, size int64
	err := t.db.QueryRowContext(ctx, `SELECT page_count, freelist_count, page_size
		FROM pragma_page_count, pragma_freelist_count, pragma_page_size`).Scan(&pages, &free, &size)
	return (pages - free) * size, free * size, err
}

// blobBytes is the on-disk size of the content-addressed body store.
func (t *Traffic) blobBytes() int64 {
	var total int64
	root := filepath.Join(t.dir, "_blobs")
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d == nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

// PruneResult reports one pruning pass.
type PruneResult struct {
	Deleted    int64 `json:"deleted"`
	ByAge      int64 `json:"by_age"`
	BySize     int64 `json:"by_size"`
	Reclaimed  int64 `json:"reclaimed"`
	BlobsBytes int64 `json:"blobs_bytes"`
}

// PruneOnce applies the policy.
//
// keepHashes are blob hashes the evidence store still points at: a bound finding
// keeps the snapshot's hash, not a copy of the bytes, so those blobs must survive
// the garbage collection that follows a prune. protectHosts are hosts owned by a
// live task — they are exempt from the age rule and are deleted last under
// pressure, so an operator can still review what a running task did last week.
func (t *Traffic) PruneOnce(ctx context.Context, keepHashes, protectHosts map[string]struct{}) (PruneResult, error) {
	var res PruneResult
	pol := t.Retention()
	if pol.Days <= 0 && pol.MaxBytes <= 0 {
		return res, nil
	}
	before := t.indexBytes()
	blobsBefore := t.blobBytes()

	exclude := make([]string, 0, len(protectHosts))
	for h := range protectHosts {
		exclude = append(exclude, h)
	}
	sort.Strings(exclude)
	// 200 → 50：trigram 全文索引的删除很贵（实测 200 条/批 ≈ 40s 一把写锁），
	// 批次缩小后单次持锁时间降到 1/4，MITM 记录与其它读取不容易被拖住。
	const batch = 50
	if pol.Days > 0 {
		cutoff := time.Now().AddDate(0, 0, -pol.Days).Unix()
		// Loop, not one batch: the first pass after enabling the policy faces the
		// whole backlog, and 2 000 rows per ten minutes would take all night to
		// work through it. The deadline bounds how long one pass may hold the lock.
		deadline := time.Now().Add(5 * time.Minute)
		for {
			n, err := t.pruneBatch(ctx, `ts < ?`, []any{cutoff}, exclude, batch)
			if err != nil {
				return res, err
			}
			res.ByAge += n
			if n < int64(batch) || time.Now().After(deadline) {
				break
			}
		}
	}
	if pol.MaxBytes > 0 {
		// Aim below the cap so a prune is not re-triggered on every pass.
		target := pol.MaxBytes * 8 / 10
		for i := 0; i < 50; i++ {
			used, _, err := t.pageUsage(ctx)
			if err != nil {
				return res, err
			}
			occupied := used + t.blobBytes()
			if (i == 0 && occupied <= pol.MaxBytes) || occupied <= target {
				break
			}
			// Task-owned hosts are the last resort: when even excluding them yields
			// nothing, the cap wins over keeping their history.
			n, err := t.pruneBatch(ctx, `1=1`, nil, exclude, batch)
			if err != nil {
				return res, err
			}
			if n == 0 {
				n, err = t.pruneBatch(ctx, `1=1`, nil, nil, batch)
				if err != nil {
					return res, err
				}
			}
			if n == 0 {
				break // nothing left that may be deleted
			}
			res.BySize += n
		}
	}

	res.Deleted = res.ByAge + res.BySize
	if res.Deleted > 0 {
		if err := t.lockWriter(ctx); err != nil {
			return res, err
		}
		defer t.wmu.Unlock()
		if t.deletionPriority.Load() > 0 {
			return res, nil
		}
		t.reclaim()
		if err := t.gcBlobsExcept(keepHashes); err != nil {
			log.Printf("[traffic] 回收 body 失败: %v", err)
		}
		res.Reclaimed = before - t.indexBytes()
		res.BlobsBytes = blobsBefore - t.blobBytes()
	}
	return res, nil
}

// pruneBatch deletes at most limit exchanges matching where, skipping hosts in
// exclude. Protected hosts are excluded in SQL rather than filtered afterwards:
// a window made entirely of them would otherwise end the pass and leave every
// orphan row behind it untouched.
func (t *Traffic) pruneBatch(ctx context.Context, where string, args []any, exclude []string, limit int) (int64, error) {
	// The bodies are trigram-indexed, so one deleted body costs thousands of index
	// entries; a 2 000-row batch therefore held the write lock long enough to look
	// hung. Each batch gets its own deadline so a slow one cannot stall the pass.
	if t.deletionPriority.Load() > 0 {
		return 0, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	query := `SELECT id FROM exchanges WHERE ` + where
	argv := append([]any(nil), args...)
	if len(exclude) > 0 {
		query += ` AND host NOT IN (` + strings.TrimSuffix(strings.Repeat("?,", len(exclude)), ",") + `)`
		for _, h := range exclude {
			argv = append(argv, h)
		}
	}
	query += ` ORDER BY ts LIMIT ?`
	argv = append(argv, limit)
	rows, err := t.db.QueryContext(ctx, query, argv...)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}

	if err := t.lockWriter(ctx); err != nil {
		return 0, err
	}
	defer t.wmu.Unlock()
	if t.deletionPriority.Load() > 0 {
		return 0, nil
	}
	tx, err := t.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op once committed
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	argv = make([]any, len(ids))
	for i, id := range ids {
		argv[i] = id
	}
	n, err := t.deleteWhereContext(ctx, tx, `id IN (`+placeholders+`)`, argv...)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("提交流量保留清理: %w", err)
	}
	return n, nil
}

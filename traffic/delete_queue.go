package traffic

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// PrioritizeDeletion lets the current maintenance batch finish, but prevents
// retention from starting another one until the foreground job yields.
func (t *Traffic) PrioritizeDeletion() func() {
	t.deletionPriority.Add(1)
	return func() { t.deletionPriority.Add(-1) }
}

func (t *Traffic) lockWriter(ctx context.Context) error {
	return t.waitWriter(ctx, nil)
}

func (t *Traffic) waitWriter(ctx context.Context, waiting func()) error {
	start := time.Now()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if t.wmu.TryLock() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(40 * time.Millisecond):
			if waiting != nil && time.Since(start) >= time.Second {
				waiting()
				waiting = nil
			}
		}
	}
}

// SnapshotDeleteIDs reads a single SQLite snapshot, without taking the
// recorder mutex. Never rescan hosts after the PostgreSQL ownership lock ends.
func (t *Traffic) SnapshotDeleteIDs(ctx context.Context, hosts []string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	tx, err := t.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var ids []string
	seen := make(map[string]bool)
	for _, host := range hosts {
		if seen[host] {
			continue
		}
		seen[host] = true
		rows, err := tx.QueryContext(ctx, `SELECT COALESCE(v.version,'') || ':' || e.id, e.path
			FROM exchanges e LEFT JOIN restored_exchange_versions v ON v.id=e.id WHERE e.host=?`, host)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var path sql.NullString
			if err := rows.Scan(&id, &path); err != nil {
				rows.Close()
				return nil, err
			}
			if path.String != "" {
				rows.Close()
				return nil, errors.New("发现旧版文件流量，需使用兼容删除接口")
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

// DeleteSnapshotBatch is idempotent: a crash between SQLite commit and the
// PostgreSQL cursor update only replays exact IDs, never an entire host.
func (t *Traffic) DeleteSnapshotBatch(ctx context.Context, ids []string) error {
	return t.DeleteSnapshotBatchWithWait(ctx, ids, nil)
}

func (t *Traffic) DeleteSnapshotBatchWithWait(ctx context.Context, ids []string, waiting func()) error {
	if len(ids) == 0 || len(ids) > 200 {
		return errors.New("流量删除批次无效")
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if err := t.waitWriter(ctx, waiting); err != nil {
		return err
	}
	defer t.wmu.Unlock()
	tx, err := t.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	args := make([]any, 0, 2*len(ids))
	for _, item := range ids {
		version, id, ok := strings.Cut(item, ":")
		if !ok || id == "" {
			return errors.New("清理清单记录无效")
		}
		args = append(args, id, version)
	}
	where := `id IN (WITH frozen(id,version) AS (VALUES ` + strings.TrimSuffix(strings.Repeat("(?,?),", len(ids)), ",") +
		`) SELECT f.id FROM frozen f LEFT JOIN restored_exchange_versions v ON v.id=f.id
		WHERE f.version=COALESCE(v.version,''))`
	if _, err := t.deleteWhereContext(ctx, tx, where, args...); err != nil {
		return err
	}
	return tx.Commit()
}

func (t *Traffic) FinishDeletion(ctx context.Context) error {
	if err := t.lockWriter(ctx); err != nil {
		return err
	}
	defer t.wmu.Unlock()
	if t.evidenceHashes == nil {
		return errors.New("无法确认快照引用")
	}
	if err := t.gcBlobs(); err != nil {
		return err
	}
	t.reclaim()
	return nil
}

// IndexFootprint measures the shared SQLite files, never per-task savings.
func (t *Traffic) IndexFootprint() (int64, bool) {
	return t.indexBytes(), t.reclaiming.Load()
}

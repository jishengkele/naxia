package traffic

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestFrozenDeletionKeepsNewAndRestoredRows(t *testing.T) {
	tr, err := Open(t.TempDir(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	ctx := t.Context()
	exec := func(query string) {
		t.Helper()
		if _, err := tr.db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO exchanges(id,host,path) VALUES ('old','one',''),('other','two','')`)
	exec(`INSERT INTO exchange_bodies(id) VALUES ('old')`)
	exec(`INSERT INTO blob_refs(hash,exchange_id) VALUES ('hash','old')`)
	ids, err := tr.SnapshotDeleteIDs(ctx, []string{"one", "one"})
	if err != nil || len(ids) != 1 {
		t.Fatalf("snapshot %v: %v", ids, err)
	}
	exec(`INSERT INTO exchanges(id,host,path) VALUES ('new','one','')`)
	if err := tr.DeleteSnapshotBatch(ctx, ids); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := tr.db.QueryRow(`SELECT (SELECT count(*) FROM exchanges WHERE id='old') +
		(SELECT count(*) FROM exchange_bodies) + (SELECT count(*) FROM blob_refs)`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("leftovers=%d err=%v", n, err)
	}
	// Simulate an archive import after SQLite commit but before cursor persistence.
	exec(`INSERT INTO exchanges(id,host,path) VALUES ('old','one','')`)
	exec(`INSERT INTO restored_exchange_versions VALUES ('old','another-copy')`)
	if err := tr.DeleteSnapshotBatch(ctx, ids); err != nil {
		t.Fatal(err)
	}
	if err := tr.db.QueryRow("SELECT count(*) FROM exchanges").Scan(&n); err != nil || n != 3 {
		t.Fatalf("replay removed unrelated data: %d, %v", n, err)
	}
	exec(`UPDATE exchanges SET path='legacy' WHERE id='new'`)
	if _, err := tr.SnapshotDeleteIDs(ctx, []string{"one"}); err == nil {
		t.Fatal("legacy tree must not be partially deleted")
	}
}

func TestDeleteWriterDeadlineAndRetentionYield(t *testing.T) {
	tr, err := Open(t.TempDir(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	tr.wmu.Lock()
	err = tr.DeleteSnapshotBatch(ctx, []string{":old"})
	tr.wmu.Unlock()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("writer wait did not respect deadline: %v", err)
	}
	if _, err := tr.db.Exec(`INSERT INTO exchanges(id,host,path) VALUES ('old','one','')`); err != nil {
		t.Fatal(err)
	}
	release := tr.PrioritizeDeletion()
	n, err := tr.pruneBatch(t.Context(), "1=1", nil, nil, 50)
	release()
	if err != nil || n != 0 {
		t.Fatalf("retention failed to yield: %d, %v", n, err)
	}
	if used, free, err := tr.pageUsage(t.Context()); err != nil || used <= 0 || free < 0 {
		t.Fatalf("page accounting: %d %d %v", used, free, err)
	}
	tr.SetEvidenceHashes(func() ([]string, error) { return nil, errors.New("offline") })
	if err := tr.FinishDeletion(t.Context()); err == nil {
		t.Fatal("missing evidence references must fail closed")
	}
}

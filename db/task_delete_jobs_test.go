package db

import (
	"errors"
	"fmt"
	"testing"
)

func TestDeletionManifestCommitsWithCascade(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	task, err := d.CreateTask("deletion manifest", "atomicity", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer d.DeleteTask(task.ID)
	job := fmt.Sprintf("manifest-%d", task.ID)
	if _, err := d.Exec(`INSERT INTO task_delete_jobs(task_id,job_id,options,phase)
		VALUES($1,$2,'{}','preparing')`, task.ID, job); err != nil {
		t.Fatal(err)
	}
	defer d.Exec("DELETE FROM task_delete_jobs WHERE job_id=$1", job)
	ids := make([]string, 1001)
	for i := range ids {
		ids[i] = fmt.Sprintf(":exchange-%d", i)
	}
	fault := errors.New("forced rollback")
	run := func(after error) error {
		_, err := d.DeleteTaskCascadePrepared(task.ID, false, false, false, func(p TaskDeletePreparation) error {
			if err := p.QueueTraffic(job, "", ids); err != nil {
				return err
			}
			return after
		})
		return err
	}
	check := func(want string, count, chunks int) {
		t.Helper()
		var phase string
		var n, parts int
		err := d.QueryRow(`SELECT phase,total,(SELECT count(*) FROM task_delete_chunks WHERE job_id=$1)
			FROM task_delete_jobs WHERE job_id=$1`, job).Scan(&phase, &n, &parts)
		if err != nil || phase != want || n != count || parts != chunks {
			t.Fatalf("phase=%s count=%d parts=%d err=%v", phase, n, parts, err)
		}
	}
	if err := run(fault); !errors.Is(err, fault) {
		t.Fatal(err)
	}
	check("preparing", 0, 0)
	if err := run(nil); err != nil {
		t.Fatal(err)
	}
	check("cleaning", 1001, 2)
}

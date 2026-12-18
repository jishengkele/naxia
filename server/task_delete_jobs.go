package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jishengkele/naxia/taskproc"
)

var errDeleteScopes = errors.New("进程登记清理未完成")
var errDeleteDiskFull = errors.New("流量磁盘可用空间低于 128 MiB")

type deletionJob struct {
	ElapsedMS       int64     `json:"elapsed_ms"`
	AssetsDeleted   *int64    `json:"assets_deleted,omitempty"`
	FindingsDeleted *int64    `json:"findings_deleted,omitempty"`
	LLMDeleted      *int64    `json:"llm_records_deleted,omitempty"`
	IndexDelta      *int64    `json:"index_delta,omitempty"`
	Reclaiming      bool      `json:"index_reclaiming,omitempty"`
	ID              string    `json:"id"`
	Task            string    `json:"task"`
	Phase           string    `json:"phase"`
	Total           int64     `json:"total"`
	Processed       int64     `json:"processed"`
	Detail          string    `json:"detail"`
	Updated         time.Time `json:"updated"`
}

func (s *Server) enqueueDeleteJob(w http.ResponseWriter, r *http.Request, id string, opts DeleteTaskOptions) {
	payload, err := json.Marshal(opts)
	if err != nil {
		writeErr(w, 400, "删除选项无效")
		return
	}
	// Publish the barrier before another lifecycle action or the worker can
	// claim a newly accepted operation. Repeated requests never take it over.
	s.deleteAdmission.Lock()
	defer s.deleteAdmission.Unlock()
	var job string
	candidate := uuid.NewString()
	// Only a pre-commit failure can be replaced. A POST-commit retry must
	// continue its original frozen manifest, even when the task is gone.
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	err = s.m.pg.QueryRowContext(ctx, `
		INSERT INTO task_delete_jobs(task_id,job_id,options,phase)
		SELECT id,$2,$3,'queued' FROM tasks WHERE id=$1 AND deleted_at IS NULL
		ON CONFLICT(task_id) DO UPDATE SET
			job_id=EXCLUDED.job_id, options=EXCLUDED.options, phase='queued',
			updated_at=now(), created_at=now(), detail=''
		WHERE task_delete_jobs.phase='failed'
		RETURNING job_id`, id, candidate, string(payload)).Scan(&job)
	if errors.Is(err, sql.ErrNoRows) {
		err = s.m.pg.QueryRowContext(ctx, `SELECT job_id FROM task_delete_jobs
			WHERE task_id=$1 AND options=$2::jsonb AND phase NOT IN ('failed','recovery_required')`, id, string(payload)).Scan(&job)
	}
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, 409, "任务不存在、删除选项不同或需要人工核查")
		return
	}
	if err != nil {
		writeErr(w, 500, "无法登记删除作业")
		return
	}
	if job == candidate && s.beginTaskDelete(id) {
		s.deleteReservations.Store(id, job)
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"id": job})
}

// Install barriers before the scheduler restores tasks after a restart.
func (s *Server) restoreDeleteReservations() {
	rows, err := s.m.pg.Query(`SELECT task_id::text,job_id FROM task_delete_jobs
		WHERE phase IN ('queued','draining','preparing','recovery_required')`)
	if err != nil {
		log.Printf("[task-delete] 恢复删除保护失败: %v", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id, job string
		if err := rows.Scan(&id, &job); err != nil {
			log.Printf("[task-delete] 读取删除保护失败: %v", err)
			return
		}
		if s.engine.BeginDelete(id) {
			s.deleteReservations.Store(id, job)
		}
	}
	if err := rows.Err(); err != nil {
		log.Printf("[task-delete] 恢复删除保护未完成: %v", err)
	}
}

func (s *Server) claimDelete(id, job string) bool {
	s.deleteAdmission.Lock()
	defer s.deleteAdmission.Unlock()
	if job != "" && s.deleteReservations.CompareAndDelete(id, job) {
		return true
	}
	return s.beginTaskDelete(id)
}

func (s *Server) listDeleteJobs(w http.ResponseWriter, r *http.Request) {
	rows, err := s.m.pg.QueryContext(r.Context(), `SELECT job_id,task_id::text,phase,total,processed,detail,updated_at,
		GREATEST(0, floor(extract(epoch FROM (updated_at-created_at))*1000))::bigint,
		assets_deleted,findings_deleted,llm_records_deleted,index_bytes_before
		FROM task_delete_jobs WHERE phase <> 'completed' OR updated_at > now()-interval '60 seconds'
		ORDER BY updated_at DESC`)
	if err != nil {
		writeErr(w, 500, "读取删除进度失败")
		return
	}
	defer rows.Close()
	var indexBytes int64
	var reclaiming bool
	if tr := s.m.traffic; tr != nil {
		indexBytes, reclaiming = tr.IndexFootprint()
	}
	jobs := []deletionJob{}
	for rows.Next() {
		var j deletionJob
		var before sql.NullInt64
		if err := rows.Scan(&j.ID, &j.Task, &j.Phase, &j.Total, &j.Processed, &j.Detail, &j.Updated,
			&j.ElapsedMS, &j.AssetsDeleted, &j.FindingsDeleted, &j.LLMDeleted, &before); err != nil {
			writeErr(w, 500, "读取删除进度失败")
			return
		}
		if j.Phase == "completed" && j.Total > 0 && s.m.traffic != nil {
			j.Reclaiming = reclaiming
			if before.Valid && before.Int64 > 0 && indexBytes > 0 && !reclaiming {
				delta := indexBytes - before.Int64
				j.IndexDelta = &delta
			}
		}
		jobs = append(jobs, j)
	}
	if rows.Err() != nil {
		writeErr(w, 500, "读取删除进度失败")
		return
	}
	writeJSON(w, 200, jobs)
}

func (s *Server) retryDeleteJob(w http.ResponseWriter, r *http.Request) {
	res, err := s.m.pg.ExecContext(r.Context(), `UPDATE task_delete_jobs SET phase='cleaning', detail='',updated_at=now()
		WHERE job_id=$1 AND phase='cleanup_failed'`, r.PathValue("job"))
	if err != nil {
		writeErr(w, 500, "无法恢复清理")
		return
	}
	if n, _ := res.RowsAffected(); n != 1 {
		writeErr(w, 409, "作业不在可重试状态")
		return
	}
	writeJSON(w, 202, map[string]bool{"accepted": true})
}

func (s *Server) setDeletePhase(job, phase, detail string) error {
	log.Printf("[task-delete] job=%s phase=%s", job, phase)
	res, err := s.m.pg.Exec(`UPDATE task_delete_jobs SET phase=$2,detail=$3,updated_at=now() WHERE job_id=$1`, job, phase, detail)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("删除作业不存在")
	}
	return nil
}

// One worker for the shared data directory. Never infer a successful commit
// from a missing task; only QueueTraffic can publish the cleaning phase.
func (s *Server) runDeleteJobs() {
	ctx := s.ctx
	for ctx.Err() == nil {
		if err := s.runDeleteQueue(ctx); err != nil && ctx.Err() == nil {
			log.Printf("[task-delete] queue: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func (s *Server) runDeleteQueue(ctx context.Context) error {
	conn, err := s.m.pg.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var locked bool
	const key = 7337741015
	if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", key).Scan(&locked); err != nil || !locked {
		return err
	}
	defer conn.ExecContext(context.Background(), "SELECT pg_advisory_unlock($1)", key)
	// A crash during filesystem staging may leave partially renamed files.
	// Never purge them or automatically replay this pre-commit case.
	if _, err := conn.ExecContext(ctx, `UPDATE task_delete_jobs SET
		phase=CASE WHEN phase='draining' THEN 'queued' ELSE 'recovery_required' END,
		detail=CASE WHEN phase='draining' THEN '' ELSE '提交前中断，请核查任务文件暂存目录' END,
		updated_at=now() WHERE phase IN ('draining','preparing')`); err != nil {
		return err
	}
	for ctx.Err() == nil {
		var job, id, phase string
		var payload []byte
		err := conn.QueryRowContext(ctx, `SELECT job_id,task_id::text,phase,options FROM task_delete_jobs
			WHERE phase IN ('queued','cleaning','reclaiming') ORDER BY (phase='queued') DESC, created_at LIMIT 1`).Scan(&job, &id, &phase, &payload)
		if errors.Is(err, sql.ErrNoRows) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Second):
				continue
			}
		}
		if err != nil {
			return err
		}
		var opts DeleteTaskOptions
		if err := json.Unmarshal(payload, &opts); err != nil {
			return err
		}
		opts.deleteJob = job
		start := time.Now()
		err = s.processDeleteJob(ctx, id, phase, opts)
		log.Printf("[task-delete] job=%s task=%s elapsed=%s err=%v", job, id, time.Since(start), err)
		if err != nil && ctx.Err() == nil {
			detail := "任务未删除，请检查后台进程、流量兼容性和服务日志"
			var drain *deleteDrainError
			var processes *taskDeleteProcessConflict
			switch {
			case errors.As(err, &drain):
				detail = "任务尚未停止或已有删除操作，请稍后重试"
			case errors.As(err, &processes):
				detail = "后台进程仍引用任务文件，请检查服务日志"
			case errors.Is(err, context.DeadlineExceeded):
				detail = "准备流量清单超时，任务未删除"
			}
			cleanupDetail := "任务已删除，外部清理未完成，可重试"
			if errors.Is(err, errDeleteScopes) {
				cleanupDetail = "进程登记未清理，请核查存活进程、登记文件和权限后重试"
			}
			if errors.Is(err, errDeleteDiskFull) {
				cleanupDetail = "流量磁盘可用空间低于 128 MiB，释放空间后再继续"
			}
			// The durable phase, not the caller's error, decides which side of
			// the commit boundary we are on (including ambiguous commit errors).
			if _, e := conn.ExecContext(ctx, `UPDATE task_delete_jobs SET
				phase=CASE WHEN phase IN ('cleaning','reclaiming') THEN 'cleanup_failed' ELSE 'failed' END,
				detail=CASE WHEN phase IN ('cleaning','reclaiming') THEN $3::text
					ELSE $2 END,updated_at=now()
				WHERE job_id=$1 AND phase <> 'completed'`, job, detail, cleanupDetail); e != nil {
				return e
			}
		}
	}
	return ctx.Err()
}

func (s *Server) processDeleteJob(ctx context.Context, id, phase string, opts DeleteTaskOptions) error {
	job := opts.deleteJob
	tr := s.m.traffic
	if opts.DeleteTraffic && tr != nil {
		release := tr.PrioritizeDeletion()
		defer release()
	}
	if phase == "queued" {
		if tr != nil && opts.DeleteTraffic {
			before, _ := tr.IndexFootprint()
			if _, err := s.m.pg.ExecContext(ctx, `UPDATE task_delete_jobs SET index_bytes_before=$2 WHERE job_id=$1`, job, before); err != nil {
				return err
			}
		}
		if err := s.setDeletePhase(job, "draining", ""); err != nil {
			return err
		}
		start := time.Now()
		result, err := s.executeTaskDelete(ctx, id, opts)
		if err == nil {
			log.Printf("[task-delete] job=%s logical_commit=%s assets=%d detached=%d findings=%d llm_records=%d files=%t",
				job, time.Since(start), result.AssetsDeleted, result.AssetsDetached, result.FindingsDeleted, result.LLMRecordsDeleted, result.FilesDeleted)
		}
		if err != nil {
			return err
		}
	}
	var total, cursor int64
	var stage string
	if err := s.m.pg.QueryRowContext(ctx, `SELECT total,processed,stage_name FROM task_delete_jobs
		WHERE job_id=$1 AND phase IN ('cleaning','reclaiming')`, job).Scan(&total, &cursor, &stage); err != nil {
		return err
	}
	if stage != "" {
		if !filepath.IsLocal(stage) || filepath.Base(stage) != stage || !strings.HasPrefix(stage, "task-"+id+"-") {
			return errors.New("任务暂存目录无效")
		}
		if err := os.RemoveAll(filepath.Join(s.m.dir, ".delete-staging", stage)); err != nil {
			return err
		}
	}
	if total > 0 && tr == nil {
		return errors.New("流量存储不可用")
	}
	batch := 50
	for cursor < total {
		var data []byte
		base := cursor / 1000 * 1000
		if err := s.m.pg.QueryRowContext(ctx, `SELECT ids FROM task_delete_chunks WHERE job_id=$1 AND first_index=$2`, job, base).Scan(&data); err != nil {
			return err
		}
		var ids []string
		if err := json.Unmarshal(data, &ids); err != nil || int64(len(ids)) != min(1000, total-base) {
			return errors.New("清理清单不完整")
		}
		for cursor-base < int64(len(ids)) {
			offset := int(cursor - base)
			// The SQLite WAL may grow while freeing pages. Back off on a nearly
			// full filesystem instead of starting an unbounded rewrite.
			if free, _, err := archiveDiskSpace(filepath.Join(s.m.dir, "traffic")); err == nil {
				if free < 128<<20 {
					return errDeleteDiskFull
				}
				if free < 512<<20 {
					batch = 10
				}
			}
			part := ids[offset:min(len(ids), offset+batch)]
			start := time.Now()
			var batchErr error
			for attempt := 0; attempt < 3; attempt++ {
				batchErr = tr.DeleteSnapshotBatchWithWait(ctx, part, func() {
					log.Printf("[task-delete] job=%s offset=%d waiting for SQLite writer", job, cursor)
					_, _ = s.m.pg.ExecContext(ctx, `UPDATE task_delete_jobs SET detail='等待流量库写锁',updated_at=now()
						WHERE job_id=$1 AND phase='cleaning'`, job)
				})
				if batchErr == nil || ctx.Err() != nil || !errors.Is(batchErr, context.DeadlineExceeded) {
					break
				}
				batch = max(10, batch/2)
				part = ids[offset:min(len(ids), offset+batch)]
				log.Printf("[task-delete] job=%s offset=%d timeout attempt=%d", job, cursor, attempt+1)
				if attempt < 2 {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(time.Second << attempt):
					}
				}
			}
			if batchErr != nil {
				return fmt.Errorf("清理批次 %d: %w", cursor, batchErr)
			}
			elapsed := time.Since(start)
			cursor += int64(len(part))
			var queued bool
			if err := s.m.pg.QueryRowContext(ctx, `UPDATE task_delete_jobs SET processed=$2,detail='',updated_at=now()
				WHERE job_id=$1 AND phase='cleaning'
				RETURNING EXISTS(SELECT 1 FROM task_delete_jobs WHERE phase='queued')`, job, cursor).Scan(&queued); err != nil {
				return err
			}
			if queued {
				// Admit other requests between batches instead of leaving their
				// running tasks untouched for the duration of a large cleanup.
				return nil
			}
			if elapsed > 3*time.Second {
				batch = max(10, batch/2)
			} else if elapsed < time.Second {
				batch = min(200, batch+10)
			}
			if elapsed > 3*time.Second || cursor%1000 == 0 || cursor == total {
				log.Printf("[task-delete] job=%s processed=%d/%d batch=%d elapsed=%s", job, cursor, total, len(part), elapsed)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(min(500*time.Millisecond, elapsed/10)):
			}
		}
	}
	if total > 0 {
		if err := s.setDeletePhase(job, "reclaiming", ""); err != nil {
			return err
		}
		if err := tr.FinishDeletion(ctx); err != nil {
			return err
		}
	}
	taskID, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return err
	}
	registry := taskproc.Registry{Root: filepath.Join(s.m.dir, ".process-scopes")}
	if err := registry.Retire(ctx, taskID); err != nil {
		return fmt.Errorf("%w: %w", errDeleteScopes, err)
	}
	_, err = s.m.pg.ExecContext(ctx, `WITH purge AS (DELETE FROM task_delete_chunks WHERE job_id=$1)
		UPDATE task_delete_jobs SET phase='completed',updated_at=now() WHERE job_id=$1`, job)
	return err
}

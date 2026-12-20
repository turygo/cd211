package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/turygo/cd211/internal/domain"
	storedb "github.com/turygo/cd211/internal/store/sqlc"
)

// AriaTask 是同一快照下的下载记录及其 aria2 标识和目录。
type AriaTask struct {
	Download domain.Download
	GID      string
	Legacy   bool
	Dir      string
}

const ariaTasksByCategory = `
SELECT d.hash, d.name, d.source_kind, d.submission_uri, d.category,
       d.cloud_folder, d.save_path, d.destination_name, d.cloud_task_name,
       d.cloud_result_path, d.content_path, d.is_multi_file, d.total_size,
       d.state, d.offline_progress, d.copy_progress, d.qbit_progress,
       d.last_upstream_status, d.last_error, d.phase_started_at, d.next_run_at,
       d.lease_until, d.lease_owner, d.attempt_count, d.delete_files_requested,
       d.created_at, d.updated_at, d.completed_at, d.removed_at, d.row_version,
       d.pause_requested, d.last_error_code, d.offline_started_at, d.copy_completed_at,
       d.copy_source_path, d.tags, d.auto_tmm, d.name_overridden, d.workspace_path,
       d.private, a.gid, a.legacy, a.dir
FROM downloads AS d
JOIN aria2_tasks AS a ON a.hash = d.hash
WHERE d.category = ? AND d.state NOT IN ('DELETE_REQUESTED', 'DELETED')`

func scanAriaTask(row interface{ Scan(...any) error }) (AriaTask, error) {
	var d storedb.Download
	var task AriaTask
	if err := row.Scan(
		&d.Hash, &d.Name, &d.SourceKind, &d.SubmissionUri, &d.Category,
		&d.CloudFolder, &d.SavePath, &d.DestinationName, &d.CloudTaskName,
		&d.CloudResultPath, &d.ContentPath, &d.IsMultiFile, &d.TotalSize,
		&d.State, &d.OfflineProgress, &d.CopyProgress, &d.QbitProgress,
		&d.LastUpstreamStatus, &d.LastError, &d.PhaseStartedAt, &d.NextRunAt,
		&d.LeaseUntil, &d.LeaseOwner, &d.AttemptCount, &d.DeleteFilesRequested,
		&d.CreatedAt, &d.UpdatedAt, &d.CompletedAt, &d.RemovedAt, &d.RowVersion,
		&d.PauseRequested, &d.LastErrorCode, &d.OfflineStartedAt, &d.CopyCompletedAt,
		&d.CopySourcePath, &d.Tags, &d.AutoTmm, &d.NameOverridden, &d.WorkspacePath,
		&d.Private, &task.GID, &task.Legacy, &task.Dir,
	); err != nil {
		return AriaTask{}, err
	}
	// 重试可先提交新阶段，再由工作流补齐该阶段所需的字段。
	var err error
	task.Download, err = downloadRow(d)
	return task, err
}

func readAriaTask(row *sql.Row) (AriaTask, error) {
	task, err := scanAriaTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		return AriaTask{}, ErrNotFound
	}
	if err != nil {
		return AriaTask{}, fmt.Errorf("read aria2 task: %w", err)
	}
	return task, nil
}

func (s *Store) AriaTask(ctx context.Context, category, gid string) (AriaTask, error) {
	return readAriaTask(s.db.QueryRowContext(ctx, ariaTasksByCategory+` AND a.gid = ?`, category, gid))
}

func (s *Store) AriaByHash(ctx context.Context, category, hash string) (AriaTask, error) {
	return readAriaTask(s.db.QueryRowContext(ctx, ariaTasksByCategory+` AND d.hash = ?`, category, hash))
}

func (s *Store) AriaList(ctx context.Context, category string) ([]AriaTask, error) {
	rows, err := s.db.QueryContext(ctx, ariaTasksByCategory+` ORDER BY d.created_at DESC, d.hash ASC`, category)
	if err != nil {
		return nil, fmt.Errorf("list aria2 tasks: %w", err)
	}
	defer rows.Close()
	var tasks []AriaTask
	for rows.Next() {
		task, err := scanAriaTask(rows)
		if err != nil {
			return nil, fmt.Errorf("read listed aria2 task: %w", err)
		}
		tasks = append(tasks, task)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate aria2 tasks: %w", err)
	}
	return tasks, nil
}

func guardAriaTask(ctx context.Context, tx *sql.Tx, task AriaTask) (domain.Download, error) {
	current, err := scanAriaTask(tx.QueryRowContext(ctx, ariaTasksByCategory+` AND a.gid = ? AND d.hash = ? AND d.row_version = ?`,
		task.Download.Category, task.GID, task.Download.Hash, task.Download.RowVersion))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Download{}, ErrInvalidTransition
	}
	if err != nil {
		return domain.Download{}, fmt.Errorf("guard aria2 task: %w", err)
	}
	return current.Download, nil
}

func (s *Store) AriaRemove(ctx context.Context, task AriaTask, now time.Time) error {
	return s.applyAriaIntent(ctx, task, now, func(ctx context.Context, queries *storedb.Queries, before domain.Download, now time.Time) (bool, error) {
		return requestDeleteDownload(ctx, queries, before, false, now)
	})
}

func (s *Store) AriaPause(ctx context.Context, task AriaTask, now time.Time) error {
	return s.applyAriaIntent(ctx, task, now, func(ctx context.Context, queries *storedb.Queries, before domain.Download, now time.Time) (bool, error) {
		if before.State == domain.StateCancelRequested && before.PauseRequested {
			return false, nil
		}
		if !domain.CanPause(before) {
			return false, ErrInvalidTransition
		}
		return pauseDownload(ctx, queries, before, now)
	})
}

func (s *Store) AriaStart(ctx context.Context, task AriaTask, now time.Time) error {
	return s.applyAriaIntent(ctx, task, now, func(ctx context.Context, queries *storedb.Queries, before domain.Download, now time.Time) (bool, error) {
		switch before.State {
		case domain.StateStopped:
			return startDownload(ctx, queries, before.Hash, now)
		case domain.StateFailed:
			return retryDownload(ctx, queries, before.Hash, domain.RetryTarget(before), now)
		default:
			return false, ErrInvalidTransition
		}
	})
}

func (s *Store) applyAriaIntent(ctx context.Context, task AriaTask, now time.Time, apply func(context.Context, *storedb.Queries, domain.Download, time.Time) (bool, error)) error {
	if now.IsZero() {
		return ErrInvalidTransition
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin aria2 intent: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	before, err := guardAriaTask(ctx, tx, task)
	if err != nil {
		return err
	}
	emitted, err := apply(ctx, s.queries.WithTx(tx), before, now)
	if err != nil {
		return err
	}
	if err := s.commitEventTx(tx, emitted); err != nil {
		return fmt.Errorf("commit aria2 intent: %w", err)
	}
	return nil
}

func (s *Store) AriaSetSavePath(ctx context.Context, task AriaTask, dir string, now time.Time) error {
	return s.setSavePath(ctx, task.Download.Hash, dir, task.Download.RowVersion, now, &task)
}

// AriaMoved 仅记录客户端上报的移动目录；原始下载路径继续用于工作区和清理。
func (s *Store) AriaMoved(ctx context.Context, task AriaTask, dir string) error {
	result, err := s.db.ExecContext(ctx, `
UPDATE aria2_tasks SET dir = ?
WHERE hash = ? AND gid = ? AND dir = ?
  AND EXISTS (
      SELECT 1 FROM downloads AS d
      WHERE d.hash = aria2_tasks.hash AND d.category = ? AND d.row_version = ? AND d.state = 'COMPLETED'
  )`, dir, task.Download.Hash, task.GID, task.Dir, task.Download.Category, task.Download.RowVersion)
	if err != nil {
		return fmt.Errorf("record moved aria2 directory: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count moved aria2 tasks: %w", err)
	}
	if updated != 1 {
		return ErrInvalidTransition
	}
	return nil
}

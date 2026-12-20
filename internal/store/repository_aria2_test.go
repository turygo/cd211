package store

import (
	"context"
	"errors"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/turygo/cd211/internal/domain"
	storedb "github.com/turygo/cd211/internal/store/sqlc"
)

func TestAriaTaskMigrationAndResume(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "store.db")
	db := openDatabaseAtMigration(t, path, 19)
	fixtures := []struct {
		seed, category string
		state          domain.State
		legacy         bool
	}{
		{"a", "tv", domain.StateCompleted, true},
		{"b", "tv", domain.StateFailed, true},
		{"c", "tv", domain.StateAccepted, false},
		{"d", "tv", domain.StateCancelled, false},
		{"e", "tv", domain.StateDeleteRequested, false},
		{"f", "tv", domain.StateDeleted, false},
		{"1", "TV", domain.StateStopped, false},
		{"2", "", domain.StateStopped, false},
	}
	for _, fixture := range fixtures {
		d := testSubmission(fixture.seed, now).Download
		d.Category, d.State, d.NextRunAt = fixture.category, fixture.state, nil
		if d.State == domain.StateCompleted {
			d.CloudResultPath, d.CopySourcePath, d.ContentPath = "/cloud/ready", "/cloud/ready", "/downloads/ready"
			d.CompletedAt = &now
		}
		if !d.State.Visible() {
			d.RemovedAt = &now
		}
		if err := storedb.New(db).InsertDownload(ctx, insertDownloadParams(d)); err != nil {
			_ = db.Close()
			t.Fatalf("insert legacy %s download: %v", fixture.state, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	tasks, err := s.AriaList(ctx, "tv")
	if err != nil || len(tasks) != 4 {
		t.Fatalf("AriaList(tv) = %d tasks, %v; want four visible tasks", len(tasks), err)
	}
	gidPattern := regexp.MustCompile(`^[0-9a-f]{16}$`)
	seen := make(map[string]bool, len(fixtures))
	for _, fixture := range fixtures {
		hash := testSubmission(fixture.seed, now).Download.Hash
		task, err := s.AriaByHash(ctx, fixture.category, hash)
		if !fixture.state.Visible() {
			if !errors.Is(err, ErrNotFound) {
				t.Errorf("AriaByHash(%s) = %v; want ErrNotFound", fixture.state, err)
			}
			continue
		}
		if err != nil || task.Download.State != fixture.state || task.Legacy != fixture.legacy || task.Dir != "" {
			t.Fatalf("backfilled %s: state=%s legacy=%t dir=%q err=%v", fixture.state, task.Download.State, task.Legacy, task.Dir, err)
		}
		if !gidPattern.MatchString(task.GID) || task.GID == "0000000000000000" || seen[task.GID] {
			t.Fatalf("invalid or duplicate GID %q for %s", task.GID, fixture.state)
		}
		seen[task.GID] = true
		if fixture.category != "tv" {
			if _, err := s.AriaTask(ctx, "tv", task.GID); !errors.Is(err, ErrNotFound) {
				t.Errorf("AriaTask(tv, %q category) = %v; want ErrNotFound", fixture.category, err)
			}
		}
		var target domain.State
		switch fixture.state {
		case domain.StateCompleted:
			target = domain.StateVerifyingLocal
			if _, err := s.db.ExecContext(ctx, `UPDATE downloads SET state = ?, completed_at = NULL, row_version = row_version + 1 WHERE hash = ?`, target, hash); err != nil {
				t.Fatalf("set recheck state: %v", err)
			}
		case domain.StateFailed:
			if err := s.AriaStart(ctx, task, now.Add(time.Second)); err != nil {
				t.Fatalf("AriaStart(failed): %v", err)
			}
			target = domain.RetryTarget(task.Download)
		default:
			continue
		}
		resumed, err := s.AriaTask(ctx, fixture.category, task.GID)
		if err != nil || resumed.Legacy || resumed.Download.State != target {
			t.Errorf("resumed %s by original GID: state=%s legacy=%t err=%v; want %s, legacy=false", fixture.state, resumed.Download.State, resumed.Legacy, err, target)
		}
	}
}

func TestAriaTaskGuardsAndRevival(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	now := time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)
	sub := testSubmission("a", now)
	sub.Download.Category = "tv"
	sub.Download.State = domain.StateStopped
	sub.Download.NextRunAt = nil
	hash := sub.Download.Hash
	if _, inserted, err := s.CreateSubmission(ctx, sub); err != nil || !inserted {
		t.Fatalf("CreateSubmission(): inserted=%t err=%v", inserted, err)
	}
	stopped := mustAriaByHash(t, s, "tv", hash)
	if err := s.AriaSetSavePath(ctx, stopped, "/downloads/series", now); err != nil {
		t.Fatalf("AriaSetSavePath(): %v", err)
	}
	if err := s.AriaStart(ctx, stopped, now); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("AriaStart(stale row version) = %v; want ErrInvalidTransition", err)
	}
	stopped = mustAriaByHash(t, s, "tv", hash)
	if stopped.Download.SavePath != "/downloads/series" {
		t.Fatalf("save path = %q; want changed pre-copy path", stopped.Download.SavePath)
	}
	if err := s.AriaStart(ctx, stopped, now); err != nil {
		t.Fatalf("AriaStart(): %v", err)
	}
	active := mustAriaByHash(t, s, "tv", hash)
	if err := s.SetCategory(ctx, hash, "renamed", now); err != nil {
		t.Fatalf("SetCategory(): %v", err)
	}
	current := mustAriaByHash(t, s, "renamed", hash)
	active.Download.RowVersion = current.Download.RowVersion
	if err := s.AriaPause(ctx, active, now); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("AriaPause(stale category) = %v; want ErrInvalidTransition", err)
	}
	if err := s.AriaPause(ctx, current, now); err != nil {
		t.Fatalf("AriaPause(): %v", err)
	}
	paused := mustAriaByHash(t, s, "renamed", hash)
	if paused.Download.State != domain.StateCancelRequested || !paused.Download.PauseRequested {
		t.Fatalf("pause intent = %s (pause requested=%t)", paused.Download.State, paused.Download.PauseRequested)
	}
	if err := s.AriaRemove(ctx, paused, now); err != nil {
		t.Fatalf("AriaRemove(): %v", err)
	}
	if _, err := s.AriaTask(ctx, "renamed", paused.GID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("AriaTask(delete requested) = %v; want ErrNotFound", err)
	}
	claim, err := s.ClaimDue(ctx, "worker", now, time.Minute)
	if err != nil || claim == nil || claim.Download.State != domain.StateDeleteRequested || claim.Download.DeleteFilesRequested {
		t.Fatalf("ClaimDue() = (%+v, %v); want deletion without removing files", claim, err)
	}
	next := claim.Download
	next.State = domain.StateDeleted
	if err := s.CommitClaim(ctx, *claim, next); err != nil {
		t.Fatalf("CommitClaim(delete): %v", err)
	}
	sub.Download.Category = "renamed"
	if _, inserted, err := s.CreateSubmission(ctx, sub); err != nil || !inserted {
		t.Fatalf("CreateSubmission(revive): inserted=%t err=%v", inserted, err)
	}
	revived := mustAriaByHash(t, s, "renamed", hash)
	if revived.GID == paused.GID || revived.Legacy || revived.Dir != "" {
		t.Fatalf("revived mapping = gid %q legacy=%t dir=%q; want new clean mapping", revived.GID, revived.Legacy, revived.Dir)
	}
	if _, err := s.AriaTask(ctx, "renamed", paused.GID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("AriaTask(retired GID) = %v; want ErrNotFound", err)
	}
	paused.Download.RowVersion = revived.Download.RowVersion
	if err := s.AriaRemove(ctx, paused, now); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("AriaRemove(retired GID at current row version) = %v; want ErrInvalidTransition", err)
	}
	if err := s.AriaSetSavePath(ctx, paused, "/downloads/stale", now); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("AriaSetSavePath(retired GID at current row version) = %v; want ErrInvalidTransition", err)
	}
}

func TestAriaMovedPreservesNativePathsAndRejectsStaleDirectory(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	now := time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)
	sub := testSubmission("b", now)
	sub.Download.State = domain.StateVerifyingLocal
	sub.Download.CloudResultPath, sub.Download.CopySourcePath = "/cloud/ready", "/cloud/ready"
	hash := sub.Download.Hash
	if _, inserted, err := s.CreateSubmission(ctx, sub); err != nil || !inserted {
		t.Fatalf("CreateSubmission(): inserted=%t err=%v", inserted, err)
	}
	working := mustAriaByHash(t, s, "", hash)
	if err := s.AriaMoved(ctx, working, "/downloads/moved"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("AriaMoved(verifying) = %v; want ErrInvalidTransition", err)
	}
	claim, err := s.ClaimDue(ctx, "worker", now, time.Minute)
	if err != nil || claim == nil {
		t.Fatalf("ClaimDue() = (%+v, %v)", claim, err)
	}
	next := claim.Download
	next.State, next.ContentPath, next.CompletedAt = domain.StateCompleted, "/downloads/original.mkv", &now
	if err := s.CommitClaim(ctx, *claim, next); err != nil {
		t.Fatalf("CommitClaim(completed): %v", err)
	}
	completed := mustAriaByHash(t, s, "", hash)
	if err := s.AriaMoved(ctx, completed, "/downloads/moved"); err != nil {
		t.Fatalf("AriaMoved(): %v", err)
	}
	if err := s.AriaMoved(ctx, completed, "/downloads/stale-move"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("AriaMoved(stale dir) = %v; want ErrInvalidTransition", err)
	}
	moved := mustAriaByHash(t, s, "", hash)
	if moved.Dir != "/downloads/moved" || moved.Download.ContentPath != completed.Download.ContentPath ||
		moved.Download.SavePath != completed.Download.SavePath || moved.Download.RowVersion != completed.Download.RowVersion {
		t.Fatalf("moved mapping changed native ownership or lost directory: dir=%q content=%q save=%q version=%d", moved.Dir, moved.Download.ContentPath, moved.Download.SavePath, moved.Download.RowVersion)
	}
	if err := s.AriaRemove(ctx, moved, now); err != nil {
		t.Fatalf("AriaRemove(completed): %v", err)
	}
	claim, err = s.ClaimDue(ctx, "worker", now, time.Minute)
	if err != nil || claim == nil {
		t.Fatalf("ClaimDue(delete) = (%+v, %v)", claim, err)
	}
	next = claim.Download
	next.State = domain.StateDeleted
	if err := s.CommitClaim(ctx, *claim, next); err != nil {
		t.Fatalf("CommitClaim(delete): %v", err)
	}
	if _, inserted, err := s.CreateSubmission(ctx, sub); err != nil || !inserted {
		t.Fatalf("CreateSubmission(revive): inserted=%t err=%v", inserted, err)
	}
	if revived := mustAriaByHash(t, s, "", hash); revived.Dir != "" {
		t.Fatalf("revived mapping retained moved directory %q", revived.Dir)
	}
}

func mustAriaByHash(t *testing.T, s *Store, category, hash string) AriaTask {
	t.Helper()
	task, err := s.AriaByHash(context.Background(), category, hash)
	if err != nil {
		t.Fatalf("AriaByHash(%q, %q): %v", category, hash, err)
	}
	return task
}

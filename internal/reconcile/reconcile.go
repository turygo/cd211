// Package reconcile advances durable download workflow rows one leased step at a time.
package reconcile

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/turygo/cd211/internal/clouddrive"
	"github.com/turygo/cd211/internal/domain"
	"github.com/turygo/cd211/internal/fsafe"
	"github.com/turygo/cd211/internal/store"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	sqlite3 "modernc.org/sqlite/lib"
)

const destinationClear = "local:destination_clear"
const cleanupCancelled = domain.UpstreamCleanupCancelled
const copyRemoved = domain.UpstreamCopyRemoved
const leaseCommitMargin = 15 * time.Second

// Repository is the durable lease and CAS boundary used by Scheduler.
type Repository interface {
	ClaimDue(context.Context, string, time.Time, time.Duration) (*store.Claim, error)
	CommitClaim(context.Context, store.Claim, domain.Download) error
	ListDownloadFiles(context.Context, string) ([]domain.DownloadFile, error)
	NextDue(context.Context, time.Time) (*time.Time, error)
}

// CloudDrive is the narrow remote operation surface used by Scheduler.
type CloudDrive interface {
	EnsureOffline(context.Context, clouddrive.OfflineSpec) (clouddrive.OfflineTask, error)
	InspectOffline(context.Context, string, string) (clouddrive.OfflineTask, bool, error)
	InspectContent(context.Context, string) (clouddrive.Content, error)
	CancelOffline(context.Context, string, string) error
	EnsureCopy(context.Context, clouddrive.CopySpec) (clouddrive.CopyTask, error)
	InspectCopy(context.Context, string, string) (clouddrive.CopyTask, bool, error)
	RemoveCopy(context.Context, string, string) error
}

type Filesystem interface {
	Verify(string, fsafe.ExpectedContent) (fsafe.VerifiedContent, error)
	VerifyUnknownType(string, string) (fsafe.UnknownContent, error)
	InspectCandidate(string, string) (bool, error)
	Delete(string, string) error
	PrepareWorkspace(string, string) (string, error)
	DeleteWorkspace(string, string) error
}

// workspaceRoot centralizes the legacy shared-layout fallback. A non-empty
// workspace belongs exclusively to this hash; empty is an intentional legacy
// row whose physical root is SavePath.
func workspaceRoot(d domain.Download) string {
	if d.WorkspacePath != "" {
		return d.WorkspacePath
	}
	return d.SavePath
}

func (s *Scheduler) prepareWorkspace(d *domain.Download) error {
	if d.WorkspacePath == "" {
		return nil
	}
	expected, err := fsafe.WorkspacePath(d.SavePath, d.Hash)
	if err != nil || d.WorkspacePath != expected {
		if err == nil {
			err = errors.New("workspace path does not match download")
		}
		return err
	}
	actual, err := s.files.PrepareWorkspace(d.SavePath, d.Hash)
	if err != nil {
		return err
	}
	if actual != d.WorkspacePath {
		return fmt.Errorf("prepared workspace path %q does not match %q", actual, d.WorkspacePath)
	}
	return nil
}

func (s *Scheduler) deleteCopyWorkspace(d *domain.Download) error {
	if d.WorkspacePath != "" {
		return s.files.DeleteWorkspace(d.SavePath, d.Hash)
	}
	if d.DestinationName == "" {
		return errors.New("copy destination name is missing")
	}
	root := workspaceRoot(*d)
	return s.files.Delete(filepath.Join(root, d.DestinationName), root)
}

// Config controls leasing, polling, and phase deadlines.
type Config struct {
	Owner                                      string
	LeaseDuration, PollInterval                time.Duration
	OfflineTimeout, CopyTimeout, VerifyTimeout time.Duration
	WorkerCount                                int
}

// Scheduler owns a crash-safe workflow reconciler.
type Scheduler struct {
	config Config
	repo   Repository
	cloud  CloudDrive
	files  Filesystem
	clock  Clock
	logger *slog.Logger
	wake   chan struct{}
}

// New validates and constructs a Scheduler.
func New(config Config, repo Repository, cloud CloudDrive, files Filesystem, clock Clock, logger *slog.Logger) (*Scheduler, error) {
	if strings.TrimSpace(config.Owner) == "" || config.LeaseDuration <= leaseCommitMargin || config.PollInterval <= 0 || config.OfflineTimeout <= 0 || config.CopyTimeout <= 0 || config.VerifyTimeout <= 0 || config.WorkerCount <= 0 {
		return nil, errors.New("invalid reconciler config")
	}
	if nilDependency(repo) || nilDependency(cloud) || nilDependency(files) || nilDependency(clock) || logger == nil {
		return nil, errors.New("nil reconciler dependency")
	}
	return &Scheduler{config: config, repo: repo, cloud: cloud, files: files, clock: clock, logger: logger, wake: make(chan struct{}, 1)}, nil
}

func nilDependency(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

// Wake asks a sleeping worker to recompute the earliest durable due time.
func (s *Scheduler) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Step claims and advances at most one durable row. Remote and filesystem work
// happens outside the repository transaction represented by the later CAS commit.
func (s *Scheduler) Step(ctx context.Context) (claimed bool, err error) {
	now := s.clock.Now()
	claim, err := s.repo.ClaimDue(ctx, s.config.Owner, now, s.config.LeaseDuration)
	if err != nil || claim == nil {
		return false, err
	}
	started := s.clock.Now()
	download := claim.Download
	if !download.State.Claimable() || download.PhaseStartedAt.IsZero() {
		s.log(download, "transition", started, "invariant")
		return true, fmt.Errorf("reconciler invariant: unclaimable state or zero phase start")
	}

	operationContext, cancelOperation := context.WithTimeout(ctx, s.config.LeaseDuration-leaseCommitMargin)
	op, decisionErr := s.decide(operationContext, &download)
	operationErr := operationContext.Err()
	cancelOperation()
	if ctx.Err() != nil {
		s.log(download, op, started, "cancelled")
		return true, ctx.Err()
	}
	if errors.Is(operationErr, context.DeadlineExceeded) {
		download = claim.Download
		s.retry(&download, domain.ProblemWorkflowOperationTimeout)
		decisionErr = nil
	}
	download.UpdatedAt = s.clock.Now()
	if decisionErr != nil {
		s.log(download, op, started, "invariant")
		return true, decisionErr
	}
	if err := s.repo.CommitClaim(ctx, *claim, download); err != nil {
		switch {
		case errors.Is(err, store.ErrClaimLost):
			s.log(download, op, started, "claim_lost")
			return true, nil
		case errors.Is(err, store.ErrDestinationConflict):
			download.DestinationName = ""
			s.fail(&download, domain.ProblemDestinationConflict)
			download.UpdatedAt = s.clock.Now()
			if failErr := s.repo.CommitClaim(ctx, *claim, download); failErr != nil {
				if errors.Is(failErr, store.ErrClaimLost) {
					s.log(download, op, started, "claim_lost")
					return true, nil
				}
				s.log(download, op, started, "commit_error")
				s.logCommitFailure(*claim, download, op, failErr)
				return true, failErr
			}
			s.log(download, op, started, "committed")
			return true, nil
		default:
			s.log(download, op, started, "commit_error")
			s.logCommitFailure(*claim, download, op, err)
			return true, err
		}
	}
	s.log(download, op, started, "committed")
	return true, nil
}

func (s *Scheduler) decide(ctx context.Context, d *domain.Download) (string, error) {
	now := s.clock.Now()
	// Copy-source resolution and destination reservation are independent
	// durable steps. Remote copy is not touched until both have committed.
	if d.State == domain.StateSubmittingCopy {
		if s.timedOut(d, now, s.config.CopyTimeout) {
			s.fail(d, s.deadlineProblem(d, domain.ProblemCopyTimeout))
			return "resolve_copy_source", nil
		}
		if d.CloudResultPath == "" {
			s.fail(d, domain.ProblemCloudContentLayoutInvalid)
			return "resolve_copy_source", nil
		}
		if d.CopySourcePath == "" {
			source, err := s.resolveCopySource(ctx, *d)
			if err != nil {
				if errors.Is(err, fsafe.ErrUnsafeExecutable) {
					s.fail(d, domain.ProblemUnsafeExecutable)
					return "resolve_copy_source", nil
				}
				if errors.Is(err, errCloudContentLayout) {
					s.fail(d, domain.ProblemCloudContentLayoutInvalid)
					return "resolve_copy_source", nil
				}
				var cloudErr *clouddrive.Error
				if errors.As(err, &cloudErr) {
					return "inspect_content", s.cloudFailure(d, err, "inspect_content")
				}
				return "resolve_copy_source", err
			}
			d.CopySourcePath = source
			d.AttemptCount, d.LastError, d.LastErrorCode = 0, "", ""
			d.NextRunAt = new(now)
			return "resolve_copy_source", nil
		}
		if d.DestinationName == "" {
			name := path.Base(path.Clean(d.CopySourcePath))
			if !safeName(name) {
				s.fail(d, domain.ProblemCloudContentLayoutInvalid)
				return "reserve_destination", nil
			}
			d.DestinationName = name
			d.AttemptCount, d.LastError, d.LastErrorCode = 0, "", ""
			d.NextRunAt = new(now)
			return "reserve_destination", nil
		}
	}
	switch d.State {
	case domain.StateAccepted:
		s.advance(d, domain.StateSubmittingOffline, now, now)
		return "transition", nil
	case domain.StateSubmittingOffline:
		if s.timedOut(d, now, s.config.OfflineTimeout) {
			return "inspect_offline", s.inspectOffline(ctx, d, now, true)
		}
		if err := s.checkOfflineManifest(ctx, *d); err != nil {
			switch {
			case errors.Is(err, fsafe.ErrUnsafeExecutable):
				s.fail(d, domain.ProblemUnsafeExecutable)
			case errors.Is(err, errCloudContentLayout):
				s.fail(d, domain.ProblemCloudContentLayoutInvalid)
			default:
				return "verify_manifest", err
			}
			return "verify_manifest", nil
		}
		now = s.clock.Now()
		if s.timedOut(d, now, s.config.OfflineTimeout) {
			return "inspect_offline", s.inspectOffline(ctx, d, now, true)
		}
		if d.LastUpstreamStatus == domain.UpstreamOfflineError {
			if err := s.cloud.CancelOffline(ctx, d.CloudFolder, d.Hash); err != nil {
				return "retry_cancel_offline", s.cloudFailure(d, err, "cancel_offline")
			}
			d.OfflineProgress, d.QbitProgress = 0, 0
			d.LastUpstreamStatus, d.LastError, d.LastErrorCode, d.AttemptCount = "", "", "", 0
			d.NextRunAt = new(now)
			return "retry_cancel_offline", nil
		}
		if d.OfflineStartedAt == nil {
			d.OfflineStartedAt = new(now)
		}
		task, err := s.cloud.EnsureOffline(ctx, clouddrive.OfflineSpec{SubmissionURI: d.SubmissionURI, CloudFolder: d.CloudFolder, Hash: d.Hash})
		if err != nil {
			return "ensure_offline", s.cloudFailure(d, err, "ensure_offline")
		}
		s.applyOfflineObservation(d, task, now, false)
		return "ensure_offline", nil
	case domain.StateWaitingOffline:
		return "inspect_offline", s.inspectOffline(ctx, d, now, s.timedOut(d, now, s.config.OfflineTimeout))
	case domain.StateSubmittingCopy:
		if s.timedOut(d, now, s.config.CopyTimeout) {
			s.fail(d, s.deadlineProblem(d, domain.ProblemCopyTimeout))
			return "ensure_copy", nil
		}
		priorCopy := strings.TrimPrefix(d.LastUpstreamStatus, cleanupCancelled+"|")
		if (priorCopy == domain.UpstreamCopyCompleted || priorCopy == domain.UpstreamCopyFailed) && !copyRemovalCompleted(d.LastUpstreamStatus) {
			if d.DestinationName == "" {
				s.fail(d, domain.ProblemInternalWorkflowError)
				return "retry_remove_copy", nil
			}
			if err := s.cloud.RemoveCopy(ctx, d.CopySourcePath, workspaceRoot(*d)); err != nil {
				return "retry_remove_copy", s.cloudFailure(d, err, "remove_copy")
			}
			d.CopyProgress, d.QbitProgress = 0, 0.9
			markCopyRemoved(d)
			d.LastError, d.LastErrorCode, d.AttemptCount = "", "", 0
			d.NextRunAt = new(now)
			return "retry_remove_copy", nil
		}
		if d.LastUpstreamStatus == copyRemoved+"|"+domain.UpstreamCopyFailed ||
			d.LastUpstreamStatus == copyRemoved+"|"+domain.UpstreamCopyCompleted {
			if d.DestinationName == "" {
				s.fail(d, domain.ProblemInternalWorkflowError)
				return "retry_delete_copy", nil
			}
			if err := s.deleteCopyWorkspace(d); err != nil {
				s.logLocalDeleteFailure(d, "retry_delete_copy", err)
				s.fail(d, domain.ProblemLocalDeleteFailed)
				d.AttemptCount++
				return "retry_delete_copy", nil
			}
			if d.WorkspacePath == "" {
				workspace, err := fsafe.WorkspacePath(d.SavePath, d.Hash)
				if err != nil {
					s.fail(d, domain.ProblemInternalWorkflowError)
					return "retry_delete_copy", nil
				}
				d.WorkspacePath = workspace
			}
			d.CopyProgress, d.QbitProgress = 0, 0.9
			d.ContentPath, d.CopyCompletedAt = "", nil
			d.LastUpstreamStatus, d.LastError, d.LastErrorCode, d.AttemptCount = domain.UpstreamOfflineFinished, "", "", 0
			d.NextRunAt = new(now)
			return "retry_delete_copy", nil
		}
		if d.LastUpstreamStatus != destinationClear {
			if err := s.prepareWorkspace(d); err != nil {
				s.handleLocalFilesystemFailure(d, err, "preflight_local", "workspace")
				return "preflight_local", nil
			}
			exists, err := s.preflightDestination(d)
			if err != nil {
				s.handleLocalFilesystemFailure(d, err, "preflight_local", "candidate")
				return "preflight_local", nil
			}
			if exists {
				s.fail(d, domain.ProblemDestinationCollision)
				return "preflight_local", nil
			}
			d.LastUpstreamStatus, d.LastError, d.LastErrorCode, d.AttemptCount = destinationClear, "", "", 0
			d.NextRunAt = new(now)
			return "preflight_local", nil
		}
		root := workspaceRoot(*d)
		if err := s.prepareWorkspace(d); err != nil {
			s.handleLocalFilesystemFailure(d, err, "ensure_copy", "workspace")
			return "ensure_copy", nil
		}
		task, err := s.cloud.EnsureCopy(ctx, clouddrive.CopySpec{SourcePath: d.CopySourcePath, DestinationPath: root})
		if err != nil {
			return "ensure_copy", s.cloudFailure(d, err, "ensure_copy")
		}
		if err := validateCopyTask(task, d.CopySourcePath, root); err != nil {
			s.fail(d, domain.ProblemCloudResponseInvalid)
			return "ensure_copy", nil
		}
		d.CopyProgress, d.QbitProgress = task.Progress, copyProgress(task.Progress)
		d.LastUpstreamStatus = "copy:" + string(task.State)
		switch task.State {
		case clouddrive.CopyPending, clouddrive.CopyScanning, clouddrive.CopyScanned:
			s.advance(d, domain.StateWaitingCopy, now, now.Add(s.config.PollInterval))
		case clouddrive.CopyCompleted:
			recordCopyCompleted(d, now)
			s.advance(d, domain.StateWaitingCopy, now, now)
		case clouddrive.CopyFailed:
			s.fail(d, domain.ProblemCopyTaskFailed)
		}
		return "ensure_copy", nil
	case domain.StateWaitingCopy:
		if s.timedOut(d, now, s.config.CopyTimeout) {
			s.fail(d, s.deadlineProblem(d, domain.ProblemCopyTimeout))
			return "inspect_copy", nil
		}
		root := workspaceRoot(*d)
		task, found, err := s.cloud.InspectCopy(ctx, d.CopySourcePath, root)
		if err != nil {
			return "inspect_copy", s.cloudFailure(d, err, "inspect_copy")
		}
		if !found {
			verifyErr := s.verifyAndRecord(ctx, d)
			if verifyErr == nil {
				recordCopyCompleted(d, now)
				s.advance(d, domain.StateVerifyingLocal, now, now)
				return "verify_local", nil
			}
			if isManifestRepositoryError(verifyErr) {
				return "verify_local", verifyErr
			}
			if missingLocalContent(verifyErr) {
				s.poll(d, now)
				return "verify_local", nil
			}
			s.handleLocalFilesystemFailure(d, verifyErr, "verify_local", "candidate")
			return "verify_local", nil
		}
		if err := validateCopyTask(task, d.CopySourcePath, root); err != nil {
			s.fail(d, domain.ProblemCloudResponseInvalid)
			return "inspect_copy", nil
		}
		d.CopyProgress, d.QbitProgress = task.Progress, copyProgress(task.Progress)
		d.LastUpstreamStatus = "copy:" + string(task.State)
		switch task.State {
		case clouddrive.CopyPending, clouddrive.CopyScanning, clouddrive.CopyScanned:
			s.poll(d, now)
		case clouddrive.CopyCompleted:
			recordCopyCompleted(d, now)
			s.advance(d, domain.StateVerifyingLocal, now, now)
		case clouddrive.CopyFailed:
			s.fail(d, domain.ProblemCopyTaskFailed)
		default:
			s.fail(d, domain.ProblemCloudResponseInvalid)
		}
		return "inspect_copy", nil
	case domain.StateVerifyingLocal:
		if s.timedOut(d, now, s.config.VerifyTimeout) {
			if domain.ProblemCode(d.LastErrorCode) == domain.ProblemLocalFilesystemUnavailable {
				s.fail(d, domain.ProblemLocalFilesystemUnavailableTimeout)
			} else {
				s.fail(d, domain.ProblemLocalVerificationTimeout)
			}
			return "verify_local", nil
		}
		verifyErr := s.verifyAndRecord(ctx, d)
		if verifyErr == nil {
			// CloudDrive2 reports a directory as zero bytes and a magnet carries
			// no metadata, so the staged tree is what Sonarr and Radarr are told.
			d.OfflineProgress, d.CopyProgress, d.QbitProgress = 1, 1, 1
			d.State, d.LastError, d.LastErrorCode, d.AttemptCount = domain.StateCompleted, "", "", 0
			d.CompletedAt, d.NextRunAt = new(now), nil
			return "verify_local", nil
		}
		if isManifestRepositoryError(verifyErr) {
			return "verify_local", verifyErr
		}
		if missingLocalContent(verifyErr) {
			s.poll(d, now)
			return "verify_local", nil
		}
		s.handleLocalFilesystemFailure(d, verifyErr, "verify_local", "candidate")
		return "verify_local", nil
	case domain.StateCancelRequested:
		return s.cancel(ctx, d, now)
	case domain.StateDeleteRequested:
		return s.delete(ctx, d, now)
	default:
		return "transition", fmt.Errorf("reconciler invariant: impossible claimed state")
	}
}

func (s *Scheduler) cancel(ctx context.Context, d *domain.Download, now time.Time) (string, error) {
	if d.PauseRequested {
		return s.pause(ctx, d, now)
	}
	var err error
	op := "cancel_offline"
	if d.CopySourcePath != "" {
		root := workspaceRoot(*d)
		op, err = "remove_copy", s.cloud.RemoveCopy(ctx, d.CopySourcePath, root)
	} else {
		err = s.cloud.CancelOffline(ctx, d.CloudFolder, d.Hash)
	}
	if err != nil && (d.CopySourcePath != "" || !notFound(err)) {
		return op, s.cleanupFailure(d, err)
	}
	if d.CopySourcePath != "" {
		markCopyRemoved(d)
	} else {
		markCleanupCancelled(d)
	}
	d.State, d.LastError, d.LastErrorCode, d.AttemptCount, d.NextRunAt = domain.StateCancelled, "", "", 0, nil
	return op, nil
}

func (s *Scheduler) pause(ctx context.Context, d *domain.Download, now time.Time) (string, error) {
	if d.ContentPath != "" || d.LastUpstreamStatus == domain.UpstreamCopyCompleted {
		d.State, d.LastError, d.LastErrorCode, d.AttemptCount, d.NextRunAt = domain.StateStopped, "", "", 0, nil
		return "pause_verified_copy", nil
	}
	if d.CopySourcePath == "" {
		if err := s.cloud.CancelOffline(ctx, d.CloudFolder, d.Hash); err != nil && !notFound(err) {
			return "pause_offline", s.cleanupFailure(d, err)
		}
		d.OfflineProgress, d.CopyProgress, d.QbitProgress = 0, 0, 0
		d.LastUpstreamStatus = ""
		d.State, d.LastError, d.LastErrorCode, d.AttemptCount, d.NextRunAt = domain.StateStopped, "", "", 0, nil
		return "pause_offline", nil
	}
	if !copyRemovalCompleted(d.LastUpstreamStatus) {
		if err := s.cloud.RemoveCopy(ctx, d.CopySourcePath, workspaceRoot(*d)); err != nil {
			return "pause_remove_copy", s.cleanupFailure(d, err)
		}
		markCopyRemoved(d)
		d.LastError, d.LastErrorCode, d.AttemptCount, d.NextRunAt = "", "", 0, new(now)
		return "pause_remove_copy", nil
	}
	if d.WorkspacePath != "" {
		if err := s.files.DeleteWorkspace(d.SavePath, d.Hash); err != nil {
			s.logLocalDeleteFailure(d, "pause_copy", err)
			s.cleanupProblem(d, domain.ProblemLocalDeleteFailed)
			return "pause_copy", nil
		}
	} else if d.DestinationName == "" {
		if hasCopyEvidence(d.LastUpstreamStatus) {
			s.fail(d, domain.ProblemInternalWorkflowError)
			return "pause_copy", nil
		}
	} else {
		if err := s.files.Delete(filepath.Join(d.SavePath, d.DestinationName), d.SavePath); err != nil {
			s.logLocalDeleteFailure(d, "pause_copy", err)
			s.cleanupProblem(d, domain.ProblemLocalDeleteFailed)
			return "pause_copy", nil
		}
	}
	d.CopyProgress, d.QbitProgress = 0, 0.9
	d.LastUpstreamStatus = domain.UpstreamOfflineFinished
	d.State, d.LastError, d.LastErrorCode, d.AttemptCount, d.NextRunAt = domain.StateStopped, "", "", 0, nil
	return "pause_copy", nil
}

func (s *Scheduler) delete(ctx context.Context, d *domain.Download, now time.Time) (string, error) {
	copyNeedsRemoval := d.CopySourcePath != "" && !copyRemovalCompleted(d.LastUpstreamStatus)
	offlineNeedsCancellation := d.CopySourcePath == "" && d.CompletedAt == nil && d.ContentPath == "" && !cleanupCompleted(d.LastUpstreamStatus)
	if copyNeedsRemoval || offlineNeedsCancellation {
		var err error
		op := "cancel_offline"
		if d.CopySourcePath != "" {
			op, err = "remove_copy", s.cloud.RemoveCopy(ctx, d.CopySourcePath, workspaceRoot(*d))
		} else {
			err = s.cloud.CancelOffline(ctx, d.CloudFolder, d.Hash)
		}
		if err != nil && (d.CopySourcePath != "" || !notFound(err)) {
			return op, s.cleanupFailure(d, err)
		}
		if d.CopySourcePath != "" {
			markCopyRemoved(d)
		} else {
			markCleanupCancelled(d)
		}
		d.LastError, d.LastErrorCode, d.AttemptCount = "", "", 0
		d.NextRunAt = new(now)
		return op, nil
	}
	if d.DeleteFilesRequested {
		if d.WorkspacePath != "" {
			if err := s.files.DeleteWorkspace(d.SavePath, d.Hash); err != nil {
				s.logLocalDeleteFailure(d, "delete_local", err)
				s.cleanupProblem(d, domain.ProblemLocalDeleteFailed)
				return "delete_local", nil
			}
		} else {
			contentPath := d.ContentPath
			if contentPath == "" && hasCopyEvidence(d.LastUpstreamStatus) {
				if d.DestinationName == "" {
					s.fail(d, domain.ProblemInternalWorkflowError)
					return "delete_local", nil
				}
				contentPath = filepath.Join(d.SavePath, d.DestinationName)
			}
			if contentPath != "" {
				if err := s.files.Delete(contentPath, d.SavePath); err != nil {
					s.logLocalDeleteFailure(d, "delete_local", err)
					s.cleanupProblem(d, domain.ProblemLocalDeleteFailed)
					return "delete_local", nil
				}
			}
		}
	}
	d.State, d.LastError, d.LastErrorCode, d.AttemptCount, d.NextRunAt = domain.StateDeleted, "", "", 0, nil
	if d.RemovedAt == nil {
		d.RemovedAt = new(now)
	}
	return "delete_local", nil
}

func cleanupCompleted(status string) bool {
	return status == cleanupCancelled || strings.HasPrefix(status, cleanupCancelled+"|")
}

func markCleanupCancelled(d *domain.Download) {
	if cleanupCompleted(d.LastUpstreamStatus) {
		return
	}
	if d.LastUpstreamStatus == "" {
		d.LastUpstreamStatus = cleanupCancelled
		return
	}
	d.LastUpstreamStatus = cleanupCancelled + "|" + d.LastUpstreamStatus
}

func copyRemovalCompleted(status string) bool {
	return status == copyRemoved || strings.HasPrefix(status, copyRemoved+"|")
}

func markCopyRemoved(d *domain.Download) {
	if copyRemovalCompleted(d.LastUpstreamStatus) {
		return
	}
	status := strings.TrimPrefix(d.LastUpstreamStatus, cleanupCancelled+"|")
	if status == "" || status == cleanupCancelled {
		d.LastUpstreamStatus = copyRemoved
		return
	}
	d.LastUpstreamStatus = copyRemoved + "|" + status
}

var errCloudContentLayout = errors.New("cloud content layout invalid")

type manifestRepositoryError struct{ err error }

func (e *manifestRepositoryError) Error() string { return e.err.Error() }
func (e *manifestRepositoryError) Unwrap() error { return e.err }

func isManifestRepositoryError(err error) bool {
	var target *manifestRepositoryError
	return errors.As(err, &target)
}

// errCloudContentLayout is returned only for durable manifest/layout contradictions.

func (s *Scheduler) resolveCopySource(ctx context.Context, d domain.Download) (string, error) {
	result := path.Clean(d.CloudResultPath)
	if !safeCloudPath(d.CloudResultPath) || result != d.CloudResultPath {
		return "", errCloudContentLayout
	}
	if d.SourceKind == domain.SourceMagnet || d.IsMultiFile == nil {
		// 只在文件名可疑时向云端确认对象类型，目录名本身不触发拦截。
		if fsafe.ExecutableFilename(result) {
			content, err := s.cloud.InspectContent(ctx, result)
			if err != nil {
				return "", err
			}
			if content.Kind == clouddrive.ContentFile {
				return "", fsafe.ErrUnsafeExecutable
			}
		}
		return result, nil
	}
	manifest, err := s.repo.ListDownloadFiles(ctx, d.Hash)
	if err != nil {
		return "", &manifestRepositoryError{err: fmt.Errorf("list download manifest: %w", err)}
	}
	if err := validateManifest(d, manifest); err != nil {
		return "", errCloudContentLayout
	}
	content, err := s.cloud.InspectContent(ctx, result)
	if err != nil {
		return "", err
	}
	if content.Kind == clouddrive.ContentDirectory && len(manifest) == 1 {
		relative := filepath.ToSlash(manifest[0].RelativePath)
		if path.Base(relative) == relative {
			child := path.Join(result, relative)
			if !cloudDescendant(result, child) {
				return "", errCloudContentLayout
			}
			childContent, childErr := s.cloud.InspectContent(ctx, child)
			if childErr != nil {
				return "", childErr
			}
			if childContent.Kind != clouddrive.ContentFile || childContent.Size != manifest[0].Size {
				return "", errCloudContentLayout
			}
			if fsafe.ExecutableFilename(child) {
				return "", fsafe.ErrUnsafeExecutable
			}
			return child, nil
		}
	}
	switch {
	case *d.IsMultiFile:
		if content.Kind != clouddrive.ContentDirectory {
			return "", errCloudContentLayout
		}
		return result, nil
	case content.Kind == clouddrive.ContentFile:
		if content.Size != manifest[0].Size {
			return "", errCloudContentLayout
		}
		if fsafe.ExecutableFilename(result) {
			return "", fsafe.ErrUnsafeExecutable
		}
		return result, nil
	default:
		return "", errCloudContentLayout
	}
}

func validateManifest(d domain.Download, files []domain.DownloadFile) error {
	if d.IsMultiFile == nil {
		return nil
	}
	if *d.IsMultiFile {
		if len(files) == 0 {
			return errCloudContentLayout
		}
	} else if len(files) != 1 {
		return errCloudContentLayout
	}
	var total int64
	seen := make(map[string]struct{}, len(files))
	for index, file := range files {
		if file.DownloadHash != d.Hash || file.Index != int64(index) || file.Size < 0 || !validDownloadFilePath(file.RelativePath) {
			return errCloudContentLayout
		}
		if _, exists := seen[file.RelativePath]; exists {
			return errCloudContentLayout
		}
		seen[file.RelativePath] = struct{}{}
		if total > math.MaxInt64-file.Size {
			return errCloudContentLayout
		}
		total += file.Size
	}
	if total != d.TotalSize {
		return errCloudContentLayout
	}
	return nil
}

func validDownloadFilePath(relative string) bool {
	return relative != "" && !filepath.IsAbs(relative) && filepath.Clean(relative) == relative &&
		relative != "." && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) &&
		!strings.ContainsAny(relative, "\\\x00") && utf8.ValidString(relative) && !strings.ContainsFunc(relative, unicode.IsControl)
}

func (s *Scheduler) fileOverrides(ctx context.Context, hash string) (map[int64]domain.FileOverride, error) {
	repo, ok := s.repo.(interface {
		ListDownloadFileOverrides(context.Context, string) ([]domain.FileOverride, error)
	})
	if !ok {
		return nil, nil
	}
	overrides, err := repo.ListDownloadFileOverrides(ctx, hash)
	if err != nil {
		return nil, &manifestRepositoryError{err: err}
	}
	if len(overrides) == 0 {
		return nil, nil
	}
	byIndex := make(map[int64]domain.FileOverride, len(overrides))
	for _, override := range overrides {
		byIndex[override.FileIndex] = override
	}
	return byIndex, nil
}

func (s *Scheduler) checkOfflineManifest(ctx context.Context, d domain.Download) error {
	if d.SourceKind != domain.SourceTorrent || d.IsMultiFile == nil {
		return nil
	}
	files, err := s.repo.ListDownloadFiles(ctx, d.Hash)
	if err != nil {
		return &manifestRepositoryError{err: fmt.Errorf("list download manifest: %w", err)}
	}
	if err := validateManifest(d, files); err != nil {
		return err
	}
	overrides, err := s.fileOverrides(ctx, d.Hash)
	if err != nil {
		return err
	}
	unsafe := false
	for _, file := range files {
		if override, ok := overrides[file.Index]; ok {
			if !validDownloadFilePath(override.RelativePath) {
				return errCloudContentLayout
			}
			if override.Priority == 0 {
				continue
			}
			unsafe = unsafe || fsafe.ExecutableFilename(override.RelativePath)
		}
		unsafe = unsafe || fsafe.ExecutableFilename(file.RelativePath)
	}
	if unsafe {
		return fsafe.ErrUnsafeExecutable
	}
	return nil
}

func hasCopyEvidence(status string) bool {
	status = strings.TrimPrefix(strings.TrimPrefix(status, cleanupCancelled+"|"), copyRemoved+"|")
	switch status {
	case destinationClear,
		domain.UpstreamCopyPending,
		domain.UpstreamCopyScanning,
		domain.UpstreamCopyScanned,
		domain.UpstreamCopyCompleted,
		domain.UpstreamCopyFailed:
		return true
	default:
		return false
	}
}

// verifyAndRecord checks the staged candidate and records the verified
// metadata. A magnet without file metadata is verified by type so the staged
// tree decides file-vs-directory, size, and content path; uploaded torrents
// use their durable manifest.
func (s *Scheduler) verifyAndRecord(ctx context.Context, d *domain.Download) error {
	root := workspaceRoot(*d)
	if d.SourceKind == domain.SourceMagnet || d.IsMultiFile == nil {
		content, err := s.files.VerifyUnknownType(root, d.DestinationName)
		if err != nil {
			return err
		}
		multiFile := content.MultiFile
		d.IsMultiFile = &multiFile
		d.ContentPath, d.TotalSize = content.Path, content.Size
		return nil
	}
	files, err := s.repo.ListDownloadFiles(ctx, d.Hash)
	if err != nil {
		return &manifestRepositoryError{err: fmt.Errorf("list download manifest: %w", err)}
	}
	overrides, err := s.fileOverrides(ctx, d.Hash)
	if err != nil {
		return err
	}
	effectiveFiles := files
	var plans []fsafe.FilePlan
	if len(overrides) != 0 {
		effectiveFiles = make([]domain.DownloadFile, 0, len(files))
		plans = make([]fsafe.FilePlan, 0, len(files))
		for _, file := range files {
			plan := fsafe.FilePlan{Index: file.Index, OriginalPath: file.RelativePath, EffectivePath: file.RelativePath, Priority: 1, Size: file.Size}
			if override, ok := overrides[file.Index]; ok {
				plan.EffectivePath, plan.Priority = override.RelativePath, override.Priority
			}
			plans = append(plans, plan)
			if plan.Priority != 0 {
				file.Index = int64(len(effectiveFiles))
				file.RelativePath = plan.EffectivePath
				effectiveFiles = append(effectiveFiles, file)
			}
		}
	}
	if len(effectiveFiles) == 0 {
		return errCloudContentLayout
	}
	if planner, ok := s.files.(interface {
		ApplyFilePlan(string, string, []fsafe.FilePlan) error
	}); ok && len(plans) != 0 {
		planRoot := root
		if !copiesTorrentAsFile(*d) {
			planRoot = filepath.Join(root, d.DestinationName)
		}
		if err := planner.ApplyFilePlan(planRoot, d.Hash, plans); err != nil {
			return err
		}
	}
	effectiveDownload := *d
	var selectedSize int64
	for _, file := range effectiveFiles {
		if selectedSize > math.MaxInt64-file.Size {
			return errCloudContentLayout
		}
		selectedSize += file.Size
	}
	effectiveDownload.TotalSize = selectedSize
	if err := validateManifest(effectiveDownload, effectiveFiles); err != nil {
		return err
	}
	expected := fsafe.ExpectedContent{CandidateName: d.DestinationName, MultiFile: !copiesTorrentAsFile(*d), Files: make([]fsafe.ExpectedFile, 0, len(effectiveFiles)), CheckExecutables: true}
	for _, file := range effectiveFiles {
		expected.Files = append(expected.Files, fsafe.ExpectedFile{RelativePath: file.RelativePath, Size: file.Size})
	}
	content, err := s.files.Verify(root, expected)
	if err != nil {
		return err
	}
	d.ContentPath, d.TotalSize = content.Path, content.Size
	return nil
}

func copiesTorrentAsFile(d domain.Download) bool {
	return d.SourceKind == domain.SourceTorrent && d.IsMultiFile != nil &&
		(!*d.IsMultiFile || d.CopySourcePath != d.CloudResultPath)
}

// preflightDestination 在提交复制前安全检查预留目标，
// 不应用种子内容结构约束。
func (s *Scheduler) preflightDestination(d *domain.Download) (bool, error) {
	return s.files.InspectCandidate(workspaceRoot(*d), d.DestinationName)
}
func missingLocalContent(err error) bool {
	diagnostic := fsafe.Diagnose(err)
	return diagnostic.Kind == fsafe.FailureMissing &&
		(diagnostic.Operation == "" ||
			diagnostic.Operation == fsafe.OperationInspectCandidate ||
			diagnostic.Operation == fsafe.OperationVerifyManifest)
}

// deadlineProblem 保留最后一次持久化故障分类，没有故障观察时使用阶段超时。
func (s *Scheduler) deadlineProblem(d *domain.Download, fallback domain.ProblemCode) domain.ProblemCode {
	switch domain.ProblemCode(d.LastErrorCode) {
	case domain.ProblemCloudCopyNotReady:
		if fallback == domain.ProblemCopyTimeout {
			return domain.ProblemCloudCopyNotReadyTimeout
		}
	case domain.ProblemCloudAuthenticationRequired:
		return domain.ProblemCloudAuthenticationTimeout
	case domain.ProblemCloudUnreachable:
		return domain.ProblemCloudUnreachableTimeout
	case domain.ProblemLocalFilesystemUnavailable:
		return domain.ProblemLocalFilesystemUnavailableTimeout
	}
	return fallback
}

func (s *Scheduler) timedOut(d *domain.Download, now time.Time, limit time.Duration) bool {
	return !d.PhaseStartedAt.IsZero() && now.Sub(d.PhaseStartedAt) >= limit
}

func (s *Scheduler) advance(d *domain.Download, state domain.State, now, due time.Time) {
	d.State, d.AttemptCount, d.LastError, d.LastErrorCode = state, 0, "", ""
	d.PhaseStartedAt, d.NextRunAt = now, new(due)
}

func (s *Scheduler) poll(d *domain.Download, now time.Time) {
	d.AttemptCount, d.LastError, d.LastErrorCode = 0, "", ""
	d.NextRunAt = new(now.Add(s.config.PollInterval))
}

// fail makes the download terminal with an actionable structured problem:
// the row records both the stable code and its safe default English text.
func (s *Scheduler) fail(d *domain.Download, code domain.ProblemCode) {
	d.State, d.LastError, d.LastErrorCode, d.NextRunAt = domain.StateFailed, domain.ProblemText(code), string(code), nil
}

// retry keeps the download non-terminal and schedules the persisted
// exponential backoff with the durable structured problem.
func (s *Scheduler) retry(d *domain.Download, code domain.ProblemCode) {
	d.AttemptCount++
	d.LastError = domain.ProblemText(code)
	d.LastErrorCode = string(code)
	d.NextRunAt = new(s.clock.Now().Add(backoff(d.AttemptCount)))
}
func (s *Scheduler) handleLocalFilesystemFailure(d *domain.Download, err error, operation, pathRole string) {
	if errors.Is(err, fsafe.ErrUnsafeExecutable) {
		s.fail(d, domain.ProblemUnsafeExecutable)
		return
	}
	diagnostic := fsafe.Diagnose(err)
	if diagnostic.Kind == fsafe.FailureMissing && pathRole == "workspace" {
		diagnostic.Kind = fsafe.FailureTransient
	}
	switch diagnostic.Kind {
	case fsafe.FailurePermission:
		s.fail(d, domain.ProblemLocalPermissionDenied)
	case fsafe.FailureUnsafe:
		s.fail(d, domain.ProblemLocalPathUnsafe)
	case fsafe.FailureLayout:
		s.fail(d, domain.ProblemLocalContentLayoutInvalid)
	default:
		s.retry(d, domain.ProblemLocalFilesystemUnavailable)
	}
	s.logLocalFilesystemFailure(d, operation, pathRole, diagnostic)
}

// cleanupProblem records a durable cleanup problem without changing state, so
// the original cancellation or removal intent stays visible and retryable.
func (s *Scheduler) cleanupProblem(d *domain.Download, code domain.ProblemCode) {
	d.AttemptCount++
	d.LastError = domain.ProblemText(code)
	d.LastErrorCode = string(code)
	d.NextRunAt = nil
}

// cloudFailure records the outcome of a workflow cloud operation. The durable
// problem code is derived from the factual error kind and the operation:
// temporary, auth, and (for copy submission) not-found/rejected observations
// keep the download non-terminal, while invalid input and invalid response
// fail immediately with an actionable structured problem.
func (s *Scheduler) cloudFailure(d *domain.Download, err error, operation string) error {
	code := s.cloudProblem(err, operation)
	if s.retryObservation(err, operation) {
		s.retry(d, code)
		return nil
	}
	s.fail(d, code)
	return nil
}

// cloudProblem maps a factual CloudDrive2 error kind to the stable user-facing
// problem code for the operation being performed.
func (s *Scheduler) cloudProblem(err error, operation string) domain.ProblemCode {
	var cloudErr *clouddrive.Error
	if !errors.As(err, &cloudErr) {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return domain.ProblemCloudUnreachable
		}
		return domain.ProblemCloudResponseInvalid
	}
	switch cloudErr.Kind {
	case clouddrive.ErrorTemporary:
		return domain.ProblemCloudUnreachable
	case clouddrive.ErrorUnauthorized:
		return domain.ProblemCloudAuthenticationRequired
	case clouddrive.ErrorNotFound:
		if operation == "ensure_copy" || operation == "inspect_copy" || operation == "inspect_content" {
			return domain.ProblemCloudCopyNotReady
		}
		return domain.ProblemCloudFolderUnavailable
	case clouddrive.ErrorRejected:
		if operation == "ensure_copy" || operation == "inspect_copy" || operation == "inspect_content" {
			return domain.ProblemCloudCopyNotReady
		}
		// The workflow operation is not enough: EnsureOffline performs the
		// folder ensure before AddOfflineFiles, so a rejected CreateFolder
		// must not claim the torrent source was rejected.
		switch cloudErr.Operation {
		case "create_folder":
			return domain.ProblemCloudFolderUnavailable
		case "add_offline":
			return domain.ProblemOfflineSubmissionRejected
		default:
			return domain.ProblemCloudRequestRejected
		}
	case clouddrive.ErrorInvalidInput:
		return domain.ProblemInternalWorkflowError
	case clouddrive.ErrorInvalidResponse:
		return domain.ProblemCloudResponseInvalid
	default:
		return domain.ProblemInternalWorkflowError
	}
}

// retryObservation reports whether the observation keeps the workflow
// non-terminal. Copy submission and inspection retry on temporary, auth,
// not-found, and rejected observations; offline and cleanup operations retry
// only on temporary and auth observations.
func (s *Scheduler) retryObservation(err error, operation string) bool {
	var cloudErr *clouddrive.Error
	if !errors.As(err, &cloudErr) {
		return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
	}
	switch cloudErr.Kind {
	case clouddrive.ErrorTemporary, clouddrive.ErrorUnauthorized:
		return true
	case clouddrive.ErrorNotFound, clouddrive.ErrorRejected:
		return operation == "ensure_copy" || operation == "inspect_copy" || operation == "inspect_content"
	default:
		return false
	}
}

// cleanupFailure records the outcome of a cancellation or removal operation.
// The cleanup intent (CANCEL_REQUESTED / DELETE_REQUESTED) is preserved:
// temporary and auth observations schedule a retry, and other factual kinds
// record a durable cleanup problem without advancing state.
func (s *Scheduler) cleanupFailure(d *domain.Download, err error) error {
	code := s.cloudProblem(err, "cancel")
	if s.retryObservation(err, "cancel") {
		s.retry(d, code)
		return nil
	}
	s.cleanupProblem(d, code)
	return nil
}

func backoff(attempt int64) time.Duration {
	switch {
	case attempt <= 1:
		return 30 * time.Second
	case attempt == 2:
		return time.Minute
	case attempt == 3:
		return 2 * time.Minute
	case attempt == 4:
		return 4 * time.Minute
	default:
		return 5 * time.Minute
	}
}

func (s *Scheduler) inspectOffline(ctx context.Context, d *domain.Download, now time.Time, expired bool) error {
	task, found, err := s.cloud.InspectOffline(ctx, d.CloudFolder, d.Hash)
	if err != nil {
		if !expired {
			return s.cloudFailure(d, err, "inspect_offline")
		}
		code := s.cloudProblem(err, "inspect_offline")
		switch code {
		case domain.ProblemCloudUnreachable:
			code = domain.ProblemCloudUnreachableTimeout
		case domain.ProblemCloudAuthenticationRequired:
			code = domain.ProblemCloudAuthenticationTimeout
		case domain.ProblemCloudFolderUnavailable:
			code = domain.ProblemCloudResponseInvalid
		}
		s.fail(d, code)
		return nil
	}
	if !found {
		if expired {
			s.fail(d, domain.ProblemCloudResponseInvalid)
		} else {
			s.poll(d, now)
		}
		return nil
	}
	s.applyOfflineObservation(d, task, now, expired)
	return nil
}

func (s *Scheduler) applyOfflineObservation(d *domain.Download, task clouddrive.OfflineTask, now time.Time, expired bool) {
	if err := validateOfflineTask(d, task); err != nil {
		s.fail(d, domain.ProblemCloudResponseInvalid)
		return
	}
	s.recordOffline(d, task)
	switch task.State {
	case clouddrive.OfflineInit, clouddrive.OfflineDownloading:
		switch {
		case expired:
			s.fail(d, domain.ProblemOfflineTimeout)
		case d.State == domain.StateSubmittingOffline:
			s.advance(d, domain.StateWaitingOffline, now, now.Add(s.config.PollInterval))
		default:
			s.poll(d, now)
		}
	case clouddrive.OfflineFinished:
		d.OfflineProgress, d.QbitProgress = 1, 0.9
		s.advance(d, domain.StateSubmittingCopy, now, now)
	case clouddrive.OfflineError:
		s.fail(d, domain.ProblemOfflineDownloadFailed)
	}
}

func validateOfflineTask(d *domain.Download, task clouddrive.OfflineTask) error {
	switch task.State {
	case clouddrive.OfflineInit, clouddrive.OfflineDownloading, clouddrive.OfflineFinished, clouddrive.OfflineError:
	default:
		return errors.New("invalid offline state")
	}
	if task.InfoHash != d.Hash || task.Progress < 0 || task.Progress > 1 || task.Size < 0 || (task.Name == "" && task.SourcePath != "") || (task.Name != "" && !safeName(task.Name)) {
		return errors.New("invalid offline task")
	}
	if task.Name == "" {
		if task.State != clouddrive.OfflineInit {
			return errors.New("invalid synthetic offline task")
		}
		return nil
	}
	if !safeCloudPath(task.SourcePath) || path.Base(task.SourcePath) != task.Name || !cloudDescendant(d.CloudFolder, task.SourcePath) {
		return errors.New("invalid offline source")
	}
	return nil
}

func (s *Scheduler) recordOffline(d *domain.Download, task clouddrive.OfflineTask) {
	d.OfflineProgress, d.QbitProgress = task.Progress, offlineProgress(task.Progress)
	d.LastUpstreamStatus = "offline:" + string(task.State)
	if task.State == clouddrive.OfflineFinished {
		d.CloudTaskName, d.CloudResultPath = task.Name, task.SourcePath
		if d.SourceKind == domain.SourceMagnet && !d.NameOverridden {
			d.Name = task.Name
		}
	}
	if d.SourceKind == domain.SourceMagnet && d.TotalSize == 0 && task.Size > 0 {
		d.TotalSize = task.Size
	}
}

func recordCopyCompleted(d *domain.Download, at time.Time) {
	if d.CopyCompletedAt == nil {
		d.CopyCompletedAt = &at
	}
}

func validateCopyTask(task clouddrive.CopyTask, source, destination string) error {
	if task.SourcePath != path.Clean(source) || task.DestinationPath != path.Clean(destination) || task.Progress < 0 || task.Progress > 1 {
		return errors.New("invalid copy task")
	}
	switch task.State {
	case clouddrive.CopyPending, clouddrive.CopyScanning, clouddrive.CopyScanned, clouddrive.CopyCompleted, clouddrive.CopyFailed:
		return nil
	default:
		return errors.New("invalid copy state")
	}
}

func cloudDescendant(folder, source string) bool {
	folder, source = path.Clean(folder), path.Clean(source)
	if folder == "/" {
		return source != "/" && strings.HasPrefix(source, "/")
	}
	return strings.HasPrefix(source, folder+"/")
}

func safeCloudPath(value string) bool {
	return path.IsAbs(value) && path.Clean(value) == value && utf8.ValidString(value) && !strings.ContainsAny(value, "\\\x00") && !strings.ContainsFunc(value, unicode.IsControl)
}

func safeName(value string) bool {
	if value == "" || value == "." || value == ".." || !utf8.ValidString(value) || strings.ContainsAny(value, "/\\\x00") {
		return false
	}
	return !strings.ContainsFunc(value, unicode.IsControl)
}

func offlineProgress(value float64) float64 { return round6(0.9 * value) }
func copyProgress(value float64) float64    { return round6(0.9 + 0.09*value) }
func round6(value float64) float64          { return math.Round(value*1_000_000) / 1_000_000 }

func notFound(err error) bool { return status.Code(errors.Unwrap(err)) == codes.NotFound }

// 只提取系统操作和 errno，不输出可能含路径、文件名或凭据的错误全文。
func (s *Scheduler) logLocalDeleteFailure(d *domain.Download, operation string, err error) {
	fsOperation := "unknown"
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		switch pathErr.Op {
		case "open", "openat", "stat", "lstat", "statat", "fstatat", "chmod", "fchmod",
			"readdir", "readdirent", "unlink", "unlinkat", "rmdir", "removeat", "RemoveAll":
			fsOperation = pathErr.Op
		}
	}
	attributes := []any{
		"hash", d.Hash[:min(8, len(d.Hash))],
		"state", d.State,
		"operation", operation,
		"fs_operation", fsOperation,
		"problem", domain.ProblemLocalDeleteFailed,
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		attributes = append(attributes, "errno", uint64(errno), "errno_text", errno.Error())
	}
	s.logger.Warn("local content deletion failed", attributes...)
}
func (s *Scheduler) logLocalFilesystemFailure(d *domain.Download, operation, pathRole string, diagnostic fsafe.Diagnostic) {
	fsOperation := string(diagnostic.Operation)
	if fsOperation == "" {
		fsOperation = "unknown"
	}
	attributes := []any{
		"hash", d.Hash[:min(8, len(d.Hash))],
		"state", d.State,
		"operation", operation,
		"attempt", d.AttemptCount,
		"problem", d.LastErrorCode,
		"failure_kind", diagnostic.Kind,
		"fs_operation", fsOperation,
		"path_role", pathRole,
		"row_version", d.RowVersion,
	}
	if diagnostic.Errno != 0 {
		attributes = append(attributes, "errno", uint64(diagnostic.Errno), "errno_text", diagnostic.Errno.Error())
	}
	s.logger.Warn("local filesystem failure observed", attributes...)
}

func (s *Scheduler) log(d domain.Download, operation string, started time.Time, result string) {
	hash := d.Hash
	if len(hash) > 8 {
		hash = hash[:8]
	}
	attributes := []any{
		"hash", hash,
		"state", d.State,
		"operation", operation,
		"attempt", d.AttemptCount,
		"latency", s.clock.Now().Sub(started),
		"result", result,
	}
	if d.LastErrorCode != "" {
		attributes = append(attributes, "problem", d.LastErrorCode)
	}
	if errorText := domain.SanitizeDownloadError(d); errorText != "" {
		attributes = append(attributes, "error", errorText)
	}
	s.logger.Info("reconciled download", attributes...)
}

func (s *Scheduler) logCommitFailure(claim store.Claim, next domain.Download, operation string, err error) {
	hash := next.Hash
	if len(hash) > 8 {
		hash = hash[:8]
	}
	s.logger.Warn("reconciler commit failed", "hash", hash, "state_from", claim.State,
		"state_to", next.State, "operation", operation, "claim_version", claim.Version,
		"error_kind", repositoryErrorKind(err))
}

// 只输出已分类的错误，不记录可能包含路径、SQL 参数或凭据的错误全文。
func repositoryErrorKind(err error) string {
	switch {
	case errors.Is(err, store.ErrInvalidTransition):
		return "invalid_transition"
	case errors.Is(err, store.ErrClaimLost):
		return "claim_lost"
	case errors.Is(err, store.ErrDestinationConflict):
		return "destination_conflict"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	}
	var coded interface{ Code() int }
	if errors.As(err, &coded) {
		switch coded.Code() & 0xff {
		case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED:
			return "sqlite_busy"
		case sqlite3.SQLITE_IOERR, sqlite3.SQLITE_FULL, sqlite3.SQLITE_CANTOPEN, sqlite3.SQLITE_READONLY:
			return "database_io"
		case sqlite3.SQLITE_CORRUPT, sqlite3.SQLITE_NOTADB:
			return "database_corrupt"
		case sqlite3.SQLITE_CONSTRAINT:
			return "database_constraint"
		}
	}
	return "repository_error"
}

// Run starts the configured number of workers and returns after cancellation.
func (s *Scheduler) Run(ctx context.Context) error {
	var workers sync.WaitGroup
	workers.Add(s.config.WorkerCount)
	for range s.config.WorkerCount {
		go func() { defer workers.Done(); s.worker(ctx) }()
	}
	workers.Wait()
	return nil
}

func (s *Scheduler) worker(ctx context.Context) {
	for {
		claimed, err := s.Step(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			s.logger.Warn("reconciler repository error", "operation", "step", "result", "error", "error_kind", repositoryErrorKind(err))
			s.wait(ctx, s.config.PollInterval)
			continue
		}
		if claimed {
			continue
		}
		now := s.clock.Now()
		due, dueErr := s.repo.NextDue(ctx, now)
		if ctx.Err() != nil {
			return
		}
		if dueErr != nil {
			s.logger.Warn("reconciler repository error", "operation", "next_due", "result", "error", "error_kind", repositoryErrorKind(dueErr))
			s.wait(ctx, s.config.PollInterval)
			continue
		}
		wait := s.config.PollInterval
		if due != nil {
			wait = due.Sub(now)
			if wait < 0 {
				wait = 0
			}
		}
		s.wait(ctx, wait)
	}
}

func (s *Scheduler) wait(ctx context.Context, delay time.Duration) {
	timer := s.clock.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-s.wake:
	case <-timer.C():
	}
}

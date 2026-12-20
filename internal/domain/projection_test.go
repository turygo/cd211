package domain

import (
	"strings"
	"testing"
	"time"
)

func TestProjectEveryState(t *testing.T) {
	completedAt := projectionTime()
	tests := []struct {
		state       State
		status      string
		progress    float64
		projectable bool
	}{
		{StateAccepted, "waiting", 0, true},
		{StateStopped, "paused", 0, true},
		{StateSubmittingOffline, "active", 0, true},
		{StateWaitingOffline, "active", 0.90 * 0.40, true},
		{StateSubmittingCopy, "active", 0.90, true},
		{StateWaitingCopy, "active", 0.90 + 0.09*0.60, true},
		{StateVerifyingLocal, "active", 0.99, true},
		{StateCompleted, "complete", 1, true},
		{StateFailed, "paused", 0.25, true},
		{StateCancelRequested, "paused", 0.25, true},
		{StateCancelled, "paused", 0.25, true},
		{StateDeleteRequested, "", 0, false},
		{StateDeleted, "", 0, false},
	}

	for _, test := range tests {
		t.Run(string(test.state), func(t *testing.T) {
			download := validDownload(test.state)
			if test.state == StateCompleted {
				download.ContentPath = "/downloads/release"
				download.CompletedAt = &completedAt
			}

			projection, err := Project(download)
			if !test.projectable {
				if err == nil {
					t.Fatal("Project() error = nil, want hidden-state error")
				}
				return
			}
			if err != nil {
				t.Fatalf("Project() error = %v", err)
			}
			if projection.State != test.status || projection.Progress != test.progress {
				t.Errorf("projection = %+v, want %s / %v", projection, test.status, test.progress)
			}
		})
	}
}

func TestProjectFailedCleanupAsPaused(t *testing.T) {
	for _, state := range []State{StateCancelRequested, StateDeleteRequested} {
		t.Run(string(state), func(t *testing.T) {
			download := validDownload(state)
			download.LastError = "cleanup failed"
			projection, err := Project(download)
			if err != nil {
				t.Fatal(err)
			}
			if projection.State != "paused" || projection.Progress != 0.25 {
				t.Fatalf("failed cleanup projection = %+v", projection)
			}
		})
	}
}

func TestValidateDownloadCompletionAndPathInvariants(t *testing.T) {
	completedAt := projectionTime()
	tests := []struct {
		name   string
		mutate func(*Download)
	}{
		{
			name: "completed requires content path",
			mutate: func(download *Download) {
				download.State = StateCompleted
				download.CompletedAt = &completedAt
			},
		},
		{
			name: "completed requires completed at",
			mutate: func(download *Download) {
				download.State = StateCompleted
				download.ContentPath = "/downloads/release"
			},
		},
		{
			name: "non completed rejects completed at",
			mutate: func(download *Download) {
				download.CompletedAt = &completedAt
			},
		},
		{
			name: "content path differs from save path after cleaning",
			mutate: func(download *Download) {
				download.ContentPath = "/downloads/./"
			},
		},
		{
			name: "copy states require copy source path",
			mutate: func(download *Download) {
				download.State = StateWaitingCopy
				download.CopySourcePath = ""
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			download := validDownload(StateAccepted)
			test.mutate(&download)
			if err := ValidateDownload(download); err == nil {
				t.Fatal("ValidateDownload() error = nil, want invariant error")
			}
		})
	}
}

func TestValidateDownloadRetainsCompletionEvidenceDuringDeletion(t *testing.T) {
	completedAt := projectionTime()
	for _, state := range []State{StateDeleteRequested, StateDeleted} {
		download := validDownload(StateAccepted)
		download.State = state
		download.ContentPath = "/downloads/release"
		download.CompletedAt = &completedAt
		if err := ValidateDownload(download); err != nil {
			t.Fatalf("ValidateDownload(%s): %v", state, err)
		}
	}
}

func TestValidateDownloadRejectsInvalidDurableFieldsAndRedactsSubmissionURI(t *testing.T) {
	secretURI := "magnet:?xt=urn:btih:private-source"
	tests := []struct {
		name   string
		mutate func(*Download)
	}{
		{"submission URI", func(download *Download) { download.SubmissionURI = "" }},
		{"hash", func(download *Download) { download.Hash = strings.Repeat("A", 40) }},
		{"name", func(download *Download) { download.Name = "bad/name" }},
		{"source kind", func(download *Download) { download.SourceKind = "file" }},
		{"state", func(download *Download) { download.State = "UNKNOWN" }},
		{"category", func(download *Download) { download.Category = ".." }},
		{"cloud folder", func(download *Download) { download.CloudFolder = "relative" }},
		{"save path", func(download *Download) { download.SavePath = "relative" }},
		{"cloud result path", func(download *Download) { download.CloudResultPath = "relative" }},
		{"content path", func(download *Download) { download.ContentPath = "relative" }},
		{"cloud task name", func(download *Download) { download.CloudTaskName = "bad\nname" }},
		{"total size", func(download *Download) { download.TotalSize = -1 }},
		{"attempt count", func(download *Download) { download.AttemptCount = -1 }},
		{"row version", func(download *Download) { download.RowVersion = -1 }},
		{"offline progress", func(download *Download) { download.OfflineProgress = 1.01 }},
		{"copy progress", func(download *Download) { download.CopyProgress = -0.01 }},
		{"qbit progress", func(download *Download) { download.QbitProgress = 1.01 }},
		{"created at", func(download *Download) { download.CreatedAt = time.Time{} }},
		{"updated at", func(download *Download) { download.UpdatedAt = time.Time{} }},
		{"phase started at", func(download *Download) { download.PhaseStartedAt = time.Time{} }},
		{"lease pairing", func(download *Download) { download.LeaseOwner = "worker" }},
		{"lease until without owner", func(download *Download) {
			leaseUntil := projectionTime()
			download.LeaseUntil = &leaseUntil
		}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			download := validDownload(StateAccepted)
			download.SubmissionURI = secretURI
			test.mutate(&download)
			err := ValidateDownload(download)
			if err == nil {
				t.Fatal("ValidateDownload() error = nil, want invariant error")
			}
			if strings.Contains(err.Error(), secretURI) {
				t.Fatalf("ValidateDownload() leaked SubmissionURI in error: %q", err)
			}
		})
	}
}

func validDownload(state State) Download {
	now := projectionTime()
	download := Download{
		Hash:            "0123456789abcdef0123456789abcdef01234567",
		Name:            "release",
		SourceKind:      SourceMagnet,
		SubmissionURI:   "magnet:?xt=urn:btih:source",
		Category:        "linux",
		CloudFolder:     "/cloud/releases",
		SavePath:        "/downloads",
		CloudTaskName:   "copy-release",
		CloudResultPath: "/cloud/releases/release",
		CopySourcePath:  "/cloud/releases/release",
		TotalSize:       42,
		State:           state,
		OfflineProgress: 0.40,
		CopyProgress:    0.60,
		QbitProgress:    0.25,
		PhaseStartedAt:  now,
		CreatedAt:       now,
		UpdatedAt:       now,
		AttemptCount:    2,
		RowVersion:      3,
	}
	return download
}

func projectionTime() time.Time {
	return time.Date(2026, time.August, 6, 12, 0, 0, 0, time.UTC)
}
func TestValidateDownloadWorkspacePath(t *testing.T) {
	download := validDownload(StateAccepted)
	download.WorkspacePath = "/downloads/.cd211/" + download.Hash
	if err := ValidateDownload(download); err != nil {
		t.Fatalf("valid workspace path rejected: %v", err)
	}
	for _, workspace := range []string{
		"/downloads/.cd211/" + strings.ToUpper(download.Hash),
		"/downloads/workspace",
		"relative",
	} {
		download.WorkspacePath = workspace
		if err := ValidateDownload(download); err == nil {
			t.Errorf("workspace path %q accepted", workspace)
		}
	}
}

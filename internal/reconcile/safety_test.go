package reconcile

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/turygo/cd211/internal/clouddrive"
	"github.com/turygo/cd211/internal/domain"
	"github.com/turygo/cd211/internal/fsafe"
)

func TestExecutableManifestBeforeOfflineSubmission(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, relative, effective string
		multi, excluded, unsafe   bool
	}{
		{name: "single", relative: "Movie.mp4.EXE", unsafe: true},
		{name: "multi", relative: "Extras/bonus.SCR", multi: true, unsafe: true},
		{name: "override", relative: "episode.mkv", effective: "episode.Ps1", unsafe: true},
		{name: "unsafe original selected", relative: "episode.CMD", effective: "episode.mkv", unsafe: true},
		{name: "excluded", relative: "Extras/bonus.SCR", multi: true, excluded: true},
		{name: "directory suffix", relative: "Extras.EXE/episode.mkv", multi: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := torrentDownload(now, tc.multi, 5)
			d.State, d.CloudResultPath = domain.StateSubmittingOffline, ""
			repo := &fakeRepository{files: []domain.DownloadFile{{DownloadHash: d.Hash, RelativePath: tc.relative, Size: 5}}}
			if tc.excluded {
				d.TotalSize += 10
				repo.files = append(repo.files, domain.DownloadFile{DownloadHash: d.Hash, Index: 1, RelativePath: "episode.mkv", Size: 10})
				repo.overrides = []domain.FileOverride{{DownloadHash: d.Hash, RelativePath: tc.relative}}
			} else if tc.effective != "" {
				repo.overrides = []domain.FileOverride{{DownloadHash: d.Hash, RelativePath: tc.effective, Priority: 1}}
			}
			cloud, files := defaults()
			calls := 0
			cloud.ensureOffline = func(_ context.Context, spec clouddrive.OfflineSpec) (clouddrive.OfflineTask, error) {
				calls++
				return clouddrive.OfflineTask{InfoHash: spec.Hash, State: clouddrive.OfflineInit}, nil
			}
			got := step(t, testScheduler(t, &fakeClock{now: now}, repo, cloud, files), repo, d)
			if tc.unsafe {
				if got.State != domain.StateFailed || got.LastErrorCode != string(domain.ProblemUnsafeExecutable) || calls != 0 {
					t.Fatalf("unsafe torrent was not blocked before offline submission: %+v, %d calls", got, calls)
				}
			} else if got.State != domain.StateWaitingOffline || calls != 1 {
				t.Fatalf("safe selected manifest was not submitted: %+v, %d calls", got, calls)
			}
		})
	}
}

func TestMagnetCopySourceRejectsExecutableFileButNotDirectory(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	for _, kind := range []clouddrive.ContentKind{clouddrive.ContentFile, clouddrive.ContentDirectory} {
		t.Run(string(kind), func(t *testing.T) {
			d := baseDownload(domain.StateSubmittingCopy, now)
			d.CloudResultPath = "/cloud/payload.LnK"
			repo := &fakeRepository{}
			cloud, files := defaults()
			cloud.inspectContent = func(_ context.Context, source string) (clouddrive.Content, error) {
				return clouddrive.Content{Path: source, Kind: kind}, nil
			}
			cloud.ensureCopy = func(context.Context, clouddrive.CopySpec) (clouddrive.CopyTask, error) {
				t.Fatal("copy started before source resolution")
				return clouddrive.CopyTask{}, nil
			}
			got := step(t, testScheduler(t, &fakeClock{now: now}, repo, cloud, files), repo, d)
			if kind == clouddrive.ContentFile {
				if got.State != domain.StateFailed || got.LastErrorCode != string(domain.ProblemUnsafeExecutable) {
					t.Fatalf("unsafe cloud file was not blocked: %+v", got)
				}
			} else if got.State != domain.StateSubmittingCopy || got.CopySourcePath != d.CloudResultPath || got.LastErrorCode != "" {
				t.Fatalf("directory was not reserved for copy: %+v", got)
			}
		})
	}
}

func TestExecutableSafetyBeforeCompletion(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	var pe [68]byte
	copy(pe[:], "MZ")
	binary.LittleEndian.PutUint32(pe[0x3c:], 64)
	copy(pe[64:], "PE\x00\x00")
	for _, state := range []domain.State{domain.StateWaitingCopy, domain.StateVerifyingLocal} {
		for _, tc := range []struct {
			name, candidate, relative, effective string
			torrent, multi, disguised, extra     bool
			want                                 domain.ProblemCode
		}{
			{name: "magnet single", candidate: "movie.EXE", want: domain.ProblemUnsafeExecutable},
			{name: "magnet multi", candidate: "season", relative: "Subdir/episode.mkv", multi: true, disguised: true, want: domain.ProblemUnsafeExecutable},
			{name: "torrent single", candidate: "episode.mkv", relative: "episode.mkv", torrent: true, disguised: true, want: domain.ProblemUnsafeExecutable},
			{name: "torrent multi", candidate: "season", relative: "episode.mkv", effective: "Extras/episode.CMD", torrent: true, multi: true, want: domain.ProblemUnsafeExecutable},
			{name: "torrent unexpected file", candidate: "season", relative: "episode.mkv", torrent: true, multi: true, extra: true, want: domain.ProblemUnsafeExecutable},
			{name: "ordinary directory", candidate: "season.EXE", relative: "Extras.BAT/episode.mkv", multi: true},
		} {
			t.Run(string(state)+"/"+tc.name, func(t *testing.T) {
				root := t.TempDir()
				verifier, err := fsafe.New(root)
				if err != nil {
					t.Fatal(err)
				}
				d := baseDownload(state, now)
				d.SavePath, d.DestinationName = root, tc.candidate
				d.CloudResultPath, d.CopySourcePath = "/cloud/"+tc.candidate, "/cloud/"+tc.candidate
				if state == domain.StateVerifyingLocal {
					d.LastUpstreamStatus = domain.UpstreamRetainedContent
				}
				content := []byte("ordinary media")
				if tc.disguised {
					content = pe[:]
				}
				repo := &fakeRepository{}
				if tc.torrent {
					d.SourceKind, d.IsMultiFile, d.TotalSize = domain.SourceTorrent, new(tc.multi), int64(len(content))
					repo.files = []domain.DownloadFile{{DownloadHash: d.Hash, RelativePath: tc.relative, Size: d.TotalSize}}
					if tc.effective != "" {
						repo.overrides = []domain.FileOverride{{DownloadHash: d.Hash, RelativePath: tc.effective, Priority: 1}}
					}
				}
				filename := filepath.Join(root, tc.candidate)
				if tc.multi {
					filename = filepath.Join(filename, tc.relative)
				}
				if err := os.MkdirAll(filepath.Dir(filename), 0o770); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filename, content, 0o660); err != nil {
					t.Fatal(err)
				}
				if tc.extra {
					if err := os.WriteFile(filepath.Join(root, tc.candidate, "launcher.BAT"), []byte("unsafe"), 0o660); err != nil {
						t.Fatal(err)
					}
				}
				cloud, _ := defaults()
				scheduler := testScheduler(t, &fakeClock{now: now}, repo, cloud, verifier)
				got := step(t, scheduler, repo, d)
				if tc.want != "" {
					if got.State != domain.StateFailed || got.LastErrorCode != string(tc.want) || got.CompletedAt != nil {
						t.Fatalf("unsafe content reached verification or completion: %+v", got)
					}
					return
				}
				if state == domain.StateWaitingCopy && got.State == domain.StateVerifyingLocal {
					got = step(t, scheduler, repo, got)
				}
				if got.State != domain.StateCompleted || got.ContentPath != filepath.Join(root, tc.candidate) {
					t.Fatalf("ordinary content did not complete: %+v", got)
				}
			})
		}
	}
}

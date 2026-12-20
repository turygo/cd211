package aria2

import (
	"encoding/xml"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/turygo/cd211/internal/domain"
	"github.com/turygo/cd211/internal/store"
)

func TestTaskViewDoesNotSignalPrematureCompletion(t *testing.T) {
	d := taskViewFixture(t)
	d.ContentPath = filepath.Join(d.WorkspacePath, "episode.mkv")
	d.QbitProgress = 1
	d.LastError = "failed on https://name:password@example.invalid/download"
	for _, test := range []struct {
		name, code, wantStatus, wantTotal, wantCompleted string
		state                                            domain.State
		size                                             int64
		legacy                                           bool
	}{
		{name: "accepted", state: domain.StateAccepted, wantStatus: "waiting", wantTotal: "0", wantCompleted: "0"},
		{name: "unknown size", state: domain.StateWaitingOffline, wantStatus: "waiting", wantTotal: "0", wantCompleted: "0"},
		{name: "verifying last byte", state: domain.StateVerifyingLocal, size: 1, wantStatus: "active", wantTotal: "1", wantCompleted: "0"},
		{name: "offline rejected", state: domain.StateFailed, code: "offline_download_failed", wantStatus: "error", wantTotal: "0", wantCompleted: "0"},
		{name: "offline deadline", state: domain.StateFailed, code: "offline_timeout", wantStatus: "error", wantTotal: "0", wantCompleted: "0"},
		{name: "blocked payload", state: domain.StateFailed, code: "unsafe_executable", wantStatus: "error", wantTotal: "0", wantCompleted: "0"},
		{name: "upstream outage", state: domain.StateFailed, code: "cloud_unreachable_timeout", wantStatus: "paused", wantTotal: "0", wantCompleted: "0"},
		{name: "cancelling", state: domain.StateCancelRequested, wantStatus: "paused", wantTotal: "0", wantCompleted: "0"},
		{name: "cancelled", state: domain.StateCancelled, wantStatus: "paused", wantTotal: "0", wantCompleted: "0"},
		{name: "stopped", state: domain.StateStopped, wantStatus: "paused", wantTotal: "0", wantCompleted: "0"},
		{name: "legacy complete", state: domain.StateCompleted, size: 100, legacy: true, wantStatus: "paused", wantTotal: "100", wantCompleted: "99"},
		{name: "legacy offline rejection", state: domain.StateFailed, code: "offline_download_failed", legacy: true, wantStatus: "paused", wantTotal: "0", wantCompleted: "0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			d := d
			d.State, d.TotalSize, d.LastErrorCode = test.state, test.size, test.code
			view, err := taskView(t.Context(), nil, d, "0123456789abcdef", test.legacy, nil)
			if err != nil {
				t.Fatal(err)
			}
			if view["status"] != test.wantStatus || view["totalLength"] != test.wantTotal || view["completedLength"] != test.wantCompleted {
				t.Fatalf("status/lengths = %v/%v/%v, want %s/%s/%s", view["status"], view["totalLength"], view["completedLength"], test.wantStatus, test.wantTotal, test.wantCompleted)
			}
			files := view["files"].([]any)
			if path := files[0].(map[string]any)["path"]; len(files) != 1 || path != filepath.Join(d.WorkspacePath, ".pending") {
				t.Fatalf("unsafe pending output: %v", files)
			}
			if message := view["errorMessage"].(string); strings.Contains(message, "password") || strings.Contains(message, "example.invalid") {
				t.Fatalf("errorMessage exposes credentials: %s", message)
			}
		})
	}
}

func TestTaskViewCompletedSingleUsesOriginalPathInXML(t *testing.T) {
	d := taskViewFixture(t)
	d.State, d.TotalSize, d.IsMultiFile = domain.StateCompleted, 17, new(false)
	d.ContentPath = filepath.Join(d.WorkspacePath, "episode & title.mkv")
	const request = `<methodCall><methodName>aria2.tellStatus</methodName><params><param><value>0123456789abcdef</value></param></params></methodCall>`
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/rpc", strings.NewReader(request))
	serveRPC(w, r, true, 4096, func(_ string, _ []any) (any, *fault) {
		view, err := taskView(t.Context(), nil, d, "0123456789abcdef", false, nil)
		if err != nil {
			t.Fatal(err)
		}
		return view, nil
	})
	var response struct {
		Value taskViewXMLValue `xml:"params>param>value"`
	}
	if err := xml.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	value := response.Value
	for key, want := range map[string]string{
		"gid": "0123456789abcdef", "status": "complete", "infoHash": d.Hash, "dir": d.WorkspacePath,
		"totalLength": "17", "completedLength": "17", "downloadSpeed": "0", "uploadLength": "0", "errorCode": "0",
	} {
		if got := value.get(key).String; got != want {
			t.Errorf("%s = %q, want %q (XML: %s)", key, got, want, w.Body.String())
		}
	}
	if got := value.get("bittorrent").get("info").get("name").String; got != d.Name {
		t.Errorf("bittorrent.info.name = %q, want %q", got, d.Name)
	}
	files := value.get("files").Array
	if len(files) != 1 {
		t.Fatalf("Arr requires one file for a single download; got %v", files)
	}
	for key, want := range map[string]string{
		"path": d.ContentPath, "index": "1", "length": "17", "completedLength": "17", "selected": "true",
	} {
		if got := files[0].get(key).String; got != want {
			t.Errorf("file %s = %q, want %q", key, got, want)
		}
	}
}

func TestTaskViewMagnetDirectoryIsConfined(t *testing.T) {
	d := taskViewFixture(t)
	d.State, d.TotalSize, d.IsMultiFile = domain.StateCompleted, 3, new(true)
	d.ContentPath = filepath.Join(d.WorkspacePath, "season")
	if err := os.MkdirAll(filepath.Join(d.ContentPath, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	getView := func() map[string]any {
		t.Helper()
		view, err := taskView(t.Context(), nil, d, "0123456789abcdef", false, []string{"status", "files", "unknown"})
		if err != nil {
			t.Fatal(err)
		}
		if len(view) != 2 {
			t.Fatalf("filtered view = %v", view)
		}
		return view
	}
	view := getView()
	if path := view["files"].([]any)[0].(map[string]any)["path"]; view["status"] != "paused" || path != filepath.Join(d.WorkspacePath, ".pending") {
		t.Fatalf("empty directory points at importable output: %v", view)
	}
	paths := []string{filepath.Join(d.ContentPath, "episode.mkv"), filepath.Join(d.ContentPath, "nested", "episode2.mkv")}
	for i, path := range paths {
		if err := os.WriteFile(path, []byte(strings.Repeat("x", i+1)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	view = getView()
	files := view["files"].([]any)
	if view["status"] != "complete" || len(files) != 2 {
		t.Fatalf("complete directory view = %v", view)
	}
	for i, path := range paths {
		if got := files[i].(map[string]any)["path"]; got != path {
			t.Errorf("file %d path = %v, want %s", i, got, path)
		}
	}
	if err := os.Symlink(d.SavePath, filepath.Join(d.ContentPath, "outside")); err != nil {
		t.Fatal(err)
	}
	view = getView()
	files = view["files"].([]any)
	if view["status"] != "paused" || len(files) != 1 || files[0].(map[string]any)["path"] != "" {
		t.Fatalf("unsafe directory exposes output paths: %v", view)
	}
}

func TestTaskViewUsesSelectedEffectiveManifestPaths(t *testing.T) {
	ctx := t.Context()
	d := taskViewFixture(t)
	d.SourceKind, d.State, d.IsMultiFile, d.TotalSize = domain.SourceTorrent, domain.StateAccepted, new(true), 17
	d.SubmissionURI, d.CloudFolder = "torrent:"+d.Hash, "/remote/downloads"
	d.CreatedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	d.UpdatedAt, d.PhaseStartedAt, d.NextRunAt = d.CreatedAt, d.CreatedAt, &d.CreatedAt
	repo, err := store.Open(ctx, filepath.Join(t.TempDir(), "tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := repo.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, inserted, err := repo.CreateSubmission(ctx, domain.Submission{Download: d, Files: []domain.DownloadFile{
		{DownloadHash: d.Hash, Index: 0, RelativePath: "original.mkv", Size: 15},
		{DownloadHash: d.Hash, Index: 1, RelativePath: "unwanted.txt", Size: 2},
	}}); err != nil || !inserted {
		t.Fatalf("CreateSubmission() inserted=%t, err=%v", inserted, err)
	}
	if err := repo.SetFileOverride(ctx, d.Hash, 0, "nested/renamed.mkv", 1, d.CreatedAt); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetFileOverride(ctx, d.Hash, 1, "unwanted.txt", 0, d.CreatedAt); err != nil {
		t.Fatal(err)
	}
	d.State, d.TotalSize = domain.StateCompleted, 15
	d.ContentPath = filepath.Join(d.WorkspacePath, "season")
	d.CloudResultPath, d.CopySourcePath = "/remote/season", "/remote/season"
	view, err := taskView(ctx, repo, d, "0123456789abcdef", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	files := view["files"].([]any)
	if view["status"] != "complete" || len(files) != 1 || files[0].(map[string]any)["path"] != filepath.Join(d.ContentPath, "nested", "renamed.mkv") {
		t.Fatalf("completed manifest projection = %v", view)
	}
}

func TestTaskViewUsesNoFilePathThroughWorkspaceLink(t *testing.T) {
	d := taskViewFixture(t)
	d.State, d.TotalSize = domain.StateFailed, 1
	d.LastErrorCode = "offline_download_failed"
	if err := os.MkdirAll(filepath.Dir(d.WorkspacePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), d.WorkspacePath); err != nil {
		t.Fatal(err)
	}
	view, err := taskView(t.Context(), nil, d, "0123456789abcdef", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if path := view["files"].([]any)[0].(map[string]any)["path"]; view["status"] != "paused" || path != "" {
		t.Fatalf("linked workspace exposes output path: %v", view)
	}
}

func taskViewFixture(t *testing.T) domain.Download {
	t.Helper()
	save, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("a", 40)
	return domain.Download{
		Hash: hash, Name: "A & B", SourceKind: domain.SourceMagnet, SavePath: save,
		WorkspacePath: filepath.Join(save, ".cd211", hash),
	}
}

type taskViewXMLValue struct {
	String  string             `xml:"string"`
	Array   []taskViewXMLValue `xml:"array>data>value"`
	Members []struct {
		Name  string           `xml:"name"`
		Value taskViewXMLValue `xml:"value"`
	} `xml:"struct>member"`
}

func (v taskViewXMLValue) get(name string) taskViewXMLValue {
	for _, member := range v.Members {
		if member.Name == name {
			return member.Value
		}
	}
	return taskViewXMLValue{}
}

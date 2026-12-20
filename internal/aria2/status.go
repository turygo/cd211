package aria2

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/turygo/cd211/internal/domain"
	"github.com/turygo/cd211/internal/fsafe"
	"github.com/turygo/cd211/internal/store"
)

func statusOf(d domain.Download, legacy bool) string {
	if legacy {
		return "paused"
	}
	return d.AriaStatus()
}

func taskView(ctx context.Context, repo *store.Store, d domain.Download, gid string, legacy bool, keys []string) (map[string]any, error) {
	status := statusOf(d, legacy)
	dir := d.SavePath
	if d.WorkspacePath != "" {
		dir = d.WorkspacePath
	}
	var files []any
	workspace, workspaceErr := fsafe.WorkspacePath(d.SavePath, d.Hash)
	workspaceValid := workspaceErr == nil && (d.WorkspacePath == "" || d.WorkspacePath == workspace)
	if status == "complete" && workspaceValid {
		var unsafe bool
		var err error
		files, unsafe, err = completedTaskFiles(ctx, repo, d, dir)
		if err != nil {
			return nil, err
		}
		if unsafe {
			workspaceValid = false
		}
	}
	if len(files) == 0 && status == "complete" {
		status = "paused"
	}

	total := d.TotalSize
	complete := taskCompletedLength(total, d.QbitProgress, status)
	if len(files) == 0 {
		path := ""
		if workspaceValid {
			path = pendingTaskPath(ctx, workspace)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if path == "" {
			status = "paused"
		}
		files = []any{taskFile(1, path, total, complete)}
	}
	errorCode := "0"
	if status == "error" {
		errorCode = "1"
	}
	message := domain.ProblemText(domain.ProblemCode(d.LastErrorCode))
	if message == "" && d.State == domain.StateFailed {
		message = "Download failed."
	}
	view := map[string]any{
		"gid": gid, "status": status, "infoHash": d.Hash, "dir": dir, "files": files,
		"bittorrent":  map[string]any{"info": map[string]any{"name": d.Name}},
		"totalLength": strconv.FormatInt(total, 10), "completedLength": strconv.FormatInt(complete, 10),
		"downloadSpeed": "0", "uploadSpeed": "0", "uploadLength": "0", "numSeeders": "0", "connections": "0",
		"errorCode": errorCode, "errorMessage": message,
	}
	if len(keys) != 0 {
		for key := range view {
			if !slices.Contains(keys, key) {
				delete(view, key)
			}
		}
	}
	return view, nil
}

func taskCompletedLength(total int64, progress float64, status string) int64 {
	if status == "complete" {
		return total
	}
	if total == 0 || !(progress > 0) {
		return 0
	}
	if progress >= 1 {
		return total - 1
	}
	return min(int64(float64(total)*progress), total-1)
}

func taskFile(index int64, path string, size, complete int64) map[string]any {
	return map[string]any{
		"index": strconv.FormatInt(index, 10), "path": path,
		"length": strconv.FormatInt(size, 10), "completedLength": strconv.FormatInt(complete, 10), "selected": "true",
	}
}

func completedTaskFiles(ctx context.Context, repo *store.Store, d domain.Download, dir string) ([]any, bool, error) {
	relative, err := filepath.Rel(dir, d.ContentPath)
	if err != nil || filepath.Clean(d.ContentPath) != d.ContentPath || !taskRelativePath(relative) {
		return nil, true, nil
	}
	if d.WorkspacePath == "" {
		for part := range strings.SplitSeq(relative, string(filepath.Separator)) {
			if strings.EqualFold(part, ".cd211") {
				return nil, true, nil
			}
		}
	}
	info, safe := inspectTaskPath(string(filepath.Separator), d.ContentPath)
	if !safe {
		return nil, true, nil
	}

	multi := info != nil && info.IsDir()
	if d.IsMultiFile != nil {
		multi = *d.IsMultiFile && (d.SourceKind != domain.SourceTorrent || d.CopySourcePath == d.CloudResultPath)
	}
	if info != nil && multi != info.IsDir() {
		return nil, true, nil
	}
	if !multi && (info != nil || d.IsMultiFile != nil) {
		// 文件可能已经被 AutoBangumi 移走，仍返回验收时保存的原路径。
		return []any{taskFile(1, d.ContentPath, d.TotalSize, d.TotalSize)}, false, nil
	}

	if d.SourceKind == domain.SourceTorrent {
		manifest, err := repo.ListDownloadFiles(ctx, d.Hash)
		if err != nil {
			return nil, false, err
		}
		overrides, err := repo.ListDownloadFileOverrides(ctx, d.Hash)
		if err != nil {
			return nil, false, err
		}
		byIndex := make(map[int64]domain.FileOverride, len(overrides))
		for _, override := range overrides {
			byIndex[override.FileIndex] = override
		}
		files := make([]any, 0, len(manifest))
		for _, file := range manifest {
			relative := file.RelativePath
			if override, ok := byIndex[file.Index]; ok {
				if override.Priority == 0 {
					continue
				}
				relative = override.RelativePath
			}
			if !taskRelativePath(relative) {
				return nil, true, nil
			}
			path := filepath.Join(d.ContentPath, relative)
			entry, safe := inspectTaskPath(d.ContentPath, path)
			if !safe || (entry != nil && !entry.Mode().IsRegular()) {
				return nil, true, nil
			}
			files = append(files, taskFile(file.Index+1, path, file.Size, file.Size))
		}
		return files, false, nil
	}
	if info == nil {
		return nil, false, nil
	}
	return taskDirectoryFiles(ctx, d.ContentPath, info)
}

func taskDirectoryFiles(ctx context.Context, dir string, expected fs.FileInfo) ([]any, bool, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, !errors.Is(err, fs.ErrNotExist), nil
	}
	defer func() { _ = root.Close() }()
	current, err := root.Stat(".")
	if err != nil || !os.SameFile(expected, current) {
		return nil, true, nil
	}
	var files []any
	unsafe := false
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			if !errors.Is(walkErr, fs.ErrNotExist) {
				unsafe = true
				return fs.SkipAll
			}
			return nil
		}
		if path == "." {
			return nil
		}
		if !taskRelativePath(path) || entry.Type()&fs.ModeSymlink != 0 {
			unsafe = true
			return fs.SkipAll
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || !info.Mode().IsRegular() {
			unsafe = true
			return fs.SkipAll
		}
		files = append(files, taskFile(int64(len(files))+1, filepath.Join(dir, path), info.Size(), info.Size()))
		return nil
	})
	if unsafe {
		return nil, true, err
	}
	return files, false, err
}

func taskRelativePath(path string) bool {
	return path != "." && fs.ValidPath(filepath.ToSlash(path)) &&
		!strings.Contains(path, `\`) && !strings.ContainsFunc(path, unicode.IsControl)
}

// 从已检查的基准目录开始逐层检查，拒绝链接，允许已被移走的文件。
func inspectTaskPath(base, path string) (fs.FileInfo, bool) {
	if path != base {
		parent, safe := inspectTaskPath(base, filepath.Dir(path))
		if !safe || parent == nil || !parent.IsDir() {
			return nil, safe && parent == nil
		}
	}
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, true
	}
	return info, err == nil && (info.IsDir() || info.Mode().IsRegular())
}

// 只报告隔离工作区内尚不存在的占位路径，不使用提交方提供的文件名。
func pendingTaskPath(ctx context.Context, workspace string) string {
	info, safe := inspectTaskPath(string(filepath.Separator), workspace)
	if !safe || (info != nil && !info.IsDir()) {
		return ""
	}
	path := filepath.Join(workspace, ".pending")
	if info == nil {
		return path
	}
	for i := 1; ctx.Err() == nil; i++ {
		_, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return path
		}
		if err != nil {
			break
		}
		path = filepath.Join(workspace, ".pending-"+strconv.Itoa(i))
	}
	return ""
}

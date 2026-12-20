// Package fsafe validates and removes torrent content beneath a configured root.
package fsafe

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

// ExpectedFile is one authoritative torrent manifest entry.
type ExpectedFile struct {
	RelativePath string
	Size         int64
}

// ExpectedContent describes the staged candidate and its logical torrent manifest.
type ExpectedContent struct {
	CandidateName string
	MultiFile     bool
	Files         []ExpectedFile
	// CheckExecutables 在完成验证时启用；暂存路径的结构检查无需读取文件。
	CheckExecutables bool
}

// VerifiedContent is the checked content path together with the number of bytes
// actually on disk. CloudDrive2 reports zero bytes for a directory, and a magnet
// submission carries no metadata at all, so the staged content is the only
// trustworthy source for a torrent's size.
type VerifiedContent struct {
	Path string
	Size int64
}

// Verifier validates torrent content beneath localRoot.
type Verifier struct {
	localRoot string
}

// New creates a verifier rooted at an existing absolute directory.
func New(localRoot string) (*Verifier, error) {
	if !filepath.IsAbs(localRoot) {
		return nil, fmt.Errorf("fsafe: local root must be absolute")
	}
	configuredRoot := filepath.Clean(localRoot)
	if err := rejectReservedComponent(configuredRoot); err != nil {
		return nil, err
	}
	evaluatedRoot, err := filepath.EvalSymlinks(configuredRoot)
	if err != nil {
		return nil, fmt.Errorf("fsafe: resolve local root: %w", err)
	}
	evaluatedRoot = filepath.Clean(evaluatedRoot)
	if err := rejectReservedComponent(evaluatedRoot); err != nil {
		return nil, err
	}

	info, err := os.Stat(evaluatedRoot)
	if err != nil {
		return nil, fmt.Errorf("fsafe: inspect local root: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("fsafe: local root is not a directory")
	}

	return &Verifier{localRoot: evaluatedRoot}, nil
}

// LocalRoot returns the evaluated root used for every durable save path.
func (v *Verifier) LocalRoot() string {
	return v.localRoot
}

// ErrUnsafePath reports a directory path that is not safely confined to LocalRoot.
var ErrUnsafePath = errors.New("fsafe: unsafe path")

// ErrInvalidVisibility reports a visibility filter other than all, dirs, or files.
var ErrInvalidVisibility = errors.New("fsafe: invalid visibility")

// FailureKind 对本地文件系统故障进行可操作分类。
type FailureKind string

const (
	FailureMissing    FailureKind = "missing"
	FailureTransient  FailureKind = "transient"
	FailurePermission FailureKind = "permission"
	FailureUnsafe     FailureKind = "unsafe"
	FailureLayout     FailureKind = "layout"
)

// Operation 标识文件系统操作，不保留路径。
type Operation string

const (
	OperationPrepareWorkspace          Operation = "prepare_workspace"
	OperationValidateWorkspaceIdentity Operation = "validate_workspace_identity"
	OperationInspectCandidate          Operation = "inspect_candidate"
	OperationResolveCandidate          Operation = "resolve_candidate"
	OperationMeasureContent            Operation = "measure_content"
	OperationVerifyManifest            Operation = "verify_manifest"
	OperationInspectExecutable         Operation = "inspect_executable"
	OperationApplyFilePlan             Operation = "apply_file_plan"
)

// Failure 保留原始原因，以支持 errors.Is 和 errors.As，同时携带安全分类。
type Failure struct {
	Kind      FailureKind
	Operation Operation
	Err       error
}

func (e *Failure) Error() string {
	if e == nil {
		return "fsafe: filesystem failure"
	}
	if e.Err == nil {
		return fmt.Sprintf("fsafe: %s failed", e.Operation)
	}
	return fmt.Sprintf("fsafe: %s failed: %v", e.Operation, e.Err)
}

func (e *Failure) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Diagnostic 是可安全写入工作流日志的有界无路径诊断信息。
type Diagnostic struct {
	Kind      FailureKind
	Operation Operation
	Errno     syscall.Errno
}

// Diagnose 对本地文件系统错误分类，不暴露错误文本。
func Diagnose(err error) Diagnostic {
	if err == nil {
		return Diagnostic{}
	}
	diagnostic := Diagnostic{Kind: FailureTransient}
	var typed *Failure
	if errors.As(err, &typed) {
		diagnostic.Kind = typed.Kind
		diagnostic.Operation = typed.Operation
		var errno syscall.Errno
		if errors.As(err, &errno) {
			diagnostic.Errno = errno
		}
		return diagnostic
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		diagnostic.Errno = errno
		switch errno {
		case syscall.ENOENT:
			diagnostic.Kind = FailureMissing
		case syscall.EACCES, syscall.EPERM, syscall.EROFS:
			diagnostic.Kind = FailurePermission
		case syscall.EIO, syscall.ESTALE, syscall.EBUSY, syscall.ETIMEDOUT:
			diagnostic.Kind = FailureTransient
		}
	} else if errors.Is(err, fs.ErrNotExist) {
		diagnostic.Kind = FailureMissing
	} else if errors.Is(err, fs.ErrPermission) {
		diagnostic.Kind = FailurePermission
	}
	return diagnostic
}

func failure(kind FailureKind, operation Operation, err error) error {
	if err == nil {
		err = errors.New("filesystem validation failed")
	}
	return &Failure{Kind: kind, Operation: operation, Err: err}
}

func classifyFailure(operation Operation, fallback FailureKind, err error) error {
	if err == nil {
		return nil
	}
	var existing *Failure
	if errors.As(err, &existing) {
		return err
	}
	kind := Diagnose(err).Kind
	if kind == FailureTransient {
		kind = fallback
	}
	return failure(kind, operation, err)
}

func classifyCandidateRootFailure(err error) error {
	classified := classifyFailure(OperationResolveCandidate, FailureTransient, err)
	if Diagnose(classified).Kind == FailureMissing {
		return failure(FailureTransient, OperationResolveCandidate, err)
	}
	return classified
}

// ListDirectory returns safe absolute child paths beneath absolutePath.
//
// The requested path must be a clean absolute path whose resolved target is
// within LocalRoot. Child symlinks are resolved only for classification; the
// returned path retains the requested path's spelling.
func (v *Verifier) ListDirectory(absolutePath, visibility string) ([]string, error) {
	switch visibility {
	case "all", "dirs", "files":
	default:
		return nil, fmt.Errorf("%w: %q", ErrInvalidVisibility, visibility)
	}

	if !filepath.IsAbs(absolutePath) || filepath.Clean(absolutePath) != absolutePath {
		return nil, fmt.Errorf("%w: %q", ErrUnsafePath, absolutePath)
	}

	// EvalSymlinks is used only to preserve the historical unsafe-path
	// sentinel. The descriptor-rooted operations below are authoritative.
	evaluatedPath, err := filepath.EvalSymlinks(absolutePath)
	if err != nil {
		return nil, fmt.Errorf("fsafe: resolve directory %q: %w", absolutePath, err)
	}
	evaluatedPath = filepath.Clean(evaluatedPath)
	if !withinOrEqual(v.localRoot, evaluatedPath) {
		return nil, fmt.Errorf("%w: %q", ErrUnsafePath, absolutePath)
	}

	root, err := os.OpenRoot(v.localRoot)
	if err != nil {
		return nil, fmt.Errorf("fsafe: open local root: %w", err)
	}
	defer root.Close()
	relative, err := filepath.Rel(v.localRoot, evaluatedPath)
	if err != nil || outsideRoot(relative) {
		return nil, fmt.Errorf("%w: %q", ErrUnsafePath, absolutePath)
	}
	requested, err := root.OpenFile(relative, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("fsafe: resolve directory %q: %w", absolutePath, err)
	}
	requestedInfo, statErr := requested.Stat()
	closeErr := requested.Close()
	if statErr != nil {
		return nil, fmt.Errorf("fsafe: resolve directory %q: %w", absolutePath, statErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("fsafe: resolve directory %q: %w", absolutePath, closeErr)
	}
	if !requestedInfo.IsDir() {
		return nil, fmt.Errorf("fsafe: resolve directory %q: %w", absolutePath, syscall.ENOTDIR)
	}
	directory, err := root.OpenRoot(relative)
	if err != nil {
		return nil, fmt.Errorf("fsafe: resolve directory %q: %w", absolutePath, err)
	}
	defer directory.Close()
	handle, err := directory.Open(".")
	if err != nil {
		return nil, fmt.Errorf("fsafe: open directory %q: %w", absolutePath, err)
	}
	defer handle.Close()
	entries, err := handle.ReadDir(-1)
	if err != nil {
		return nil, fmt.Errorf("fsafe: read directory %q: %w", absolutePath, err)
	}

	result := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		childPath := filepath.Join(absolutePath, name)
		childInfo, err := directory.Lstat(name)
		if err != nil {
			// A child may disappear while the directory is being listed.
			continue
		}
		if childInfo.Mode()&os.ModeSymlink != 0 {
			evaluatedTarget, err := filepath.EvalSymlinks(childPath)
			if err != nil {
				// Broken and disappearing links are not visible.
				continue
			}
			evaluatedTarget = filepath.Clean(evaluatedTarget)
			if !withinOrEqual(v.localRoot, evaluatedTarget) {
				// Links whose targets escape LocalRoot are not visible.
				continue
			}
			targetRelative, err := filepath.Rel(v.localRoot, evaluatedTarget)
			if err != nil || outsideRoot(targetRelative) {
				continue
			}
			target, err := root.OpenFile(targetRelative, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				continue
			}
			targetInfo, statErr := target.Stat()
			closeErr := target.Close()
			if statErr != nil || closeErr != nil {
				continue
			}
			childInfo = targetInfo
		}

		isDir := childInfo.IsDir()
		isFile := childInfo.Mode().IsRegular()
		if !isDir && !isFile {
			continue
		}
		if visibility == "dirs" && !isDir {
			continue
		}
		if visibility == "files" && !isFile {
			continue
		}
		result = append(result, childPath)
	}

	sort.Strings(result)
	return result, nil
}

// ValidatePersistedRoot validates a configured save root without changing the filesystem.
// Unlike ResolveSaveRoot, the local root itself is a valid persisted root.
func (v *Verifier) ValidatePersistedRoot(savePath string) (string, error) {
	if err := validateExternalSaveRoot(savePath); err != nil {
		return "", err
	}
	evaluated, err := v.resolveSaveRoot(savePath)
	if err != nil {
		return "", err
	}
	if err := rejectReservedComponent(evaluated); err != nil {
		return "", err
	}
	return filepath.Clean(evaluated), nil
}

// ResolveSaveRoot returns the canonical save root without changing the filesystem.
func (v *Verifier) ResolveSaveRoot(savePath string) (string, bool, error) {
	if err := validateExternalSaveRoot(savePath); err != nil {
		return "", false, err
	}
	if evaluated, err := v.resolveSaveRoot(savePath); err == nil {
		if err := rejectReservedComponent(evaluated); err != nil {
			return "", false, err
		}
		if evaluated == v.localRoot {
			return "", false, fmt.Errorf("fsafe: save root must be below local root")
		}
		return evaluated, true, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", false, err
	}

	current := savePath
	var missing []string
	var evaluatedParent string
	for {
		evaluated, err := filepath.EvalSymlinks(current)
		if err == nil {
			evaluatedParent = filepath.Clean(evaluated)
			if err := rejectReservedComponent(evaluatedParent); err != nil {
				return "", false, err
			}
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", false, fmt.Errorf("fsafe: resolve save root parent: %w", err)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", false, fmt.Errorf("fsafe: save root has no existing parent")
		}
		missing = append(missing, filepath.Base(current))
		current = parent
	}
	if evaluatedParent != v.localRoot && !strictlyWithin(v.localRoot, evaluatedParent) {
		return "", false, fmt.Errorf("fsafe: save root escapes local root")
	}
	relative, err := filepath.Rel(v.localRoot, evaluatedParent)
	if err != nil || outsideRoot(relative) {
		return "", false, fmt.Errorf("fsafe: save root escapes local root")
	}
	for index := len(missing) - 1; index >= 0; index-- {
		relative = filepath.Join(relative, missing[index])
	}
	canonical := filepath.Join(v.localRoot, relative)
	if err := rejectReservedComponent(canonical); err != nil {
		return "", false, err
	}
	return canonical, false, nil
}

// validateExternalSaveRoot rejects reserved logical roots before any operation
// can mutate the filesystem. Internal callers use resolveSaveRoot directly so
// derived workspace paths remain valid roots.
func validateExternalSaveRoot(savePath string) error {
	if !filepath.IsAbs(savePath) || filepath.Clean(savePath) != savePath {
		return fmt.Errorf("fsafe: save root must be an absolute clean path")
	}
	if err := rejectReservedComponent(savePath); err != nil {
		return err
	}
	if evaluated, err := filepath.EvalSymlinks(savePath); err == nil {
		if err := rejectReservedComponent(filepath.Clean(evaluated)); err != nil {
			return err
		}
	}
	return nil
}

// saveRootMode lets CloudDrive2 copy into the staging directory and makes the
// content it creates inherit the group, which is what allows CD211 to delete it
// again. CD211 and CloudDrive2 must therefore share a group.
const (
	saveRootMode        = os.ModeSticky | os.ModeSetgid | 0o770
	workspaceParentMode = os.ModeSetgid | 0o750
	workspaceMode       = os.ModeSetgid | 0o770
)

// PrepareSaveRoot creates a missing canonical staging directory and hardens
// the resulting directory for shared use.
func (v *Verifier) PrepareSaveRoot(savePath string) (string, error) {
	if err := validateExternalSaveRoot(savePath); err != nil {
		return "", err
	}
	canonical, exists, err := v.ResolveSaveRoot(savePath)
	if err != nil {
		return "", err
	}
	if exists {
		root, evaluated, err := v.openSaveRoot(canonical)
		if err != nil {
			return "", err
		}
		defer root.Close()
		if evaluated != canonical {
			return "", fmt.Errorf("fsafe: save root changed during preparation")
		}
		if err := setRootMode(root, saveRootMode, "save root"); err != nil {
			return "", err
		}
		return canonical, nil
	}
	relative, err := filepath.Rel(v.localRoot, canonical)
	if err != nil || outsideRoot(relative) {
		return "", fmt.Errorf("fsafe: save root escapes local root")
	}
	root, err := os.OpenRoot(v.localRoot)
	if err != nil {
		return "", fmt.Errorf("fsafe: open local root: %w", err)
	}
	defer root.Close()
	if err := root.MkdirAll(relative, 0o770); err != nil {
		return "", fmt.Errorf("fsafe: create save root: %w", err)
	}
	created, err := root.OpenRoot(relative)
	if err != nil {
		return "", fmt.Errorf("fsafe: open save root: %w", err)
	}
	defer created.Close()
	if err := setRootMode(created, saveRootMode, "save root"); err != nil {
		return "", err
	}
	prepared, err := v.resolveSaveRoot(canonical)
	if err != nil {
		return "", err
	}
	if prepared != canonical {
		return "", fmt.Errorf("fsafe: save root changed during preparation")
	}
	return prepared, nil
}

// WorkspacePath derives the isolated workspace for a torrent hash.
func WorkspacePath(savePath, hash string) (string, error) {
	if !filepath.IsAbs(savePath) || filepath.Clean(savePath) != savePath {
		return "", fmt.Errorf("fsafe: save root must be an absolute clean path")
	}
	if err := validateWorkspaceHash(hash); err != nil {
		return "", err
	}
	return filepath.Join(savePath, ".cd211", hash), nil
}

// PrepareWorkspace securely creates and validates the isolated workspace for
// hash beneath savePath. The returned path preserves the logical save path.
func (v *Verifier) PrepareWorkspace(savePath, hash string) (string, error) {
	if err := validateExternalSaveRoot(savePath); err != nil {
		return "", failure(FailureUnsafe, OperationPrepareWorkspace, err)
	}
	logicalWorkspacePath, err := WorkspacePath(savePath, hash)
	if err != nil {
		return "", failure(FailureUnsafe, OperationPrepareWorkspace, err)
	}

	saveRoot, _, err := v.openWorkspaceSaveRoot(savePath)
	if err != nil {
		return "", classifyFailure(OperationPrepareWorkspace, FailureTransient, err)
	}
	defer saveRoot.Close()

	cdRoot, err := ensureWorkspaceDir(saveRoot, ".cd211", workspaceParentMode)
	if err != nil {
		return "", classifyFailure(OperationPrepareWorkspace, FailureTransient, fmt.Errorf("fsafe: prepare workspace parent: %w", err))
	}
	defer cdRoot.Close()
	cdInfo, err := saveRoot.Lstat(".cd211")
	if err != nil {
		return "", classifyFailure(OperationValidateWorkspaceIdentity, FailureTransient, fmt.Errorf("fsafe: revalidate workspace parent: %w", err))
	}
	if err := sameRootDirectory(saveRoot, ".cd211", cdInfo, cdRoot); err != nil {
		return "", err
	}
	workspaceRoot, err := ensureWorkspaceDir(cdRoot, hash, workspaceMode)
	if err != nil {
		return "", classifyFailure(OperationPrepareWorkspace, FailureTransient, fmt.Errorf("fsafe: prepare workspace: %w", err))
	}
	if err := sameRootDirectory(saveRoot, ".cd211", cdInfo, cdRoot); err != nil {
		_ = workspaceRoot.Close()
		return "", err
	}
	if err := workspaceRoot.Close(); err != nil {
		return "", classifyFailure(OperationPrepareWorkspace, FailureTransient, fmt.Errorf("fsafe: close workspace: %w", err))
	}
	return logicalWorkspacePath, nil
}

// DeleteWorkspace 在工作区目录句柄内原地删除内容，保留共享的 .cd211 父目录。
// 中断后保留的内容可继续清理，不再通过目录改名进行隔离。
func (v *Verifier) DeleteWorkspace(savePath, hash string) error {
	if _, err := WorkspacePath(savePath, hash); err != nil {
		return err
	}

	saveRoot, _, err := v.openWorkspaceSaveRoot(savePath)
	if err != nil {
		return err
	}
	defer saveRoot.Close()

	cdInfo, err := saveRoot.Lstat(".cd211")
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("fsafe: inspect workspace parent: %w", err)
	}
	if cdInfo.Mode()&os.ModeSymlink != 0 || !cdInfo.IsDir() {
		return fmt.Errorf("fsafe: workspace parent must be a directory")
	}
	cdRoot, err := saveRoot.OpenRoot(".cd211")
	if err != nil {
		return fmt.Errorf("fsafe: open workspace parent: %w", err)
	}
	defer cdRoot.Close()
	if err := sameRootDirectory(saveRoot, ".cd211", cdInfo, cdRoot); err != nil {
		return err
	}

	// 仅恢复旧版本遗留的隔离目录；不创建新目录，也不执行改名。
	quarantineInfo, err := cdRoot.Lstat(".quarantine")
	if err == nil {
		if quarantineInfo.Mode()&os.ModeSymlink != 0 || !quarantineInfo.IsDir() {
			return fmt.Errorf("fsafe: workspace quarantine must be a directory")
		}
		quarantineRoot, err := cdRoot.OpenRoot(".quarantine")
		if err != nil {
			return fmt.Errorf("fsafe: open workspace quarantine: %w", err)
		}
		defer quarantineRoot.Close()
		if err := sameRootDirectory(cdRoot, ".quarantine", quarantineInfo, quarantineRoot); err != nil {
			return err
		}
		if err := removeWorkspace(quarantineRoot, hash); err != nil {
			return fmt.Errorf("fsafe: clean legacy quarantine: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("fsafe: inspect workspace quarantine: %w", err)
	}
	if err := sameRootDirectory(saveRoot, ".cd211", cdInfo, cdRoot); err != nil {
		return err
	}
	return removeWorkspace(cdRoot, hash)
}

func validateWorkspaceHash(hash string) error {
	if len(hash) != 40 {
		return fmt.Errorf("fsafe: workspace hash must be a lowercase 40-character hex string")
	}
	for index := range len(hash) {
		char := hash[index]
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return fmt.Errorf("fsafe: workspace hash must be a lowercase 40-character hex string")
		}
	}
	return nil
}

func rejectReservedComponent(path string) error {
	for _, component := range strings.Split(filepath.Clean(path), string(filepath.Separator)) {
		if component == ".cd211" {
			return fmt.Errorf("fsafe: path contains reserved component %q", component)
		}
	}
	return nil
}

func (v *Verifier) openWorkspaceSaveRoot(savePath string) (*os.Root, string, error) {
	root, evaluatedSavePath, err := v.openSaveRoot(savePath)
	if err != nil {
		return nil, "", err
	}
	if !withinOrEqual(v.localRoot, evaluatedSavePath) {
		_ = root.Close()
		return nil, "", fmt.Errorf("fsafe: save root must be below or equal to local root")
	}
	if err := setRootMode(root, saveRootMode, "save root"); err != nil {
		_ = root.Close()
		return nil, "", err
	}
	return root, evaluatedSavePath, nil
}

func setRootMode(root *os.Root, mode os.FileMode, name string) error {
	dir, err := root.Open(".")
	if err != nil {
		return fmt.Errorf("fsafe: open %s descriptor: %w", name, err)
	}
	defer dir.Close()
	if err := dir.Chmod(mode); err != nil {
		return fmt.Errorf("fsafe: set %s mode: %w", name, err)
	}
	return nil
}

func removeWorkspace(parent *os.Root, hash string) error {
	info, err := parent.Lstat(hash)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("fsafe: inspect workspace: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("fsafe: workspace must be a directory")
	}
	child, err := parent.OpenRoot(hash)
	if err != nil {
		return fmt.Errorf("fsafe: open workspace: %w", err)
	}
	defer child.Close()
	if err := sameRootDirectory(parent, hash, info, child); err != nil {
		return err
	}
	if err := rejectWorkspaceTree(child); err != nil {
		return err
	}
	if err := sameRootDirectory(parent, hash, info, child); err != nil {
		return err
	}
	for {
		// 删除会使部分文件系统重排目录项，每批都从锚定根重新打开目录。
		dir, err := child.Open(".")
		if err != nil {
			return fmt.Errorf("fsafe: open workspace contents: %w", err)
		}
		names, err := dir.Readdirnames(128)
		closeErr := dir.Close()
		if err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("fsafe: list workspace contents: %w", err)
		}
		if closeErr != nil {
			return fmt.Errorf("fsafe: close workspace contents: %w", closeErr)
		}
		for _, name := range names {
			// 递归删除始终锚定工作区本身，不能通过共享父目录重新解析 hash。
			if err := child.RemoveAll(name); err != nil {
				return fmt.Errorf("fsafe: remove workspace contents: %w", err)
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	if err := sameRootDirectory(parent, hash, info, child); err != nil {
		return err
	}
	// 最后只删除空目录；并发写入或替换不能导致递归删除另一个工作区。
	if err := parent.Remove(hash); err != nil {
		return fmt.Errorf("fsafe: remove empty workspace: %w", err)
	}
	return nil
}

func ensureWorkspaceDir(parent *os.Root, name string, mode os.FileMode) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("fsafe: inspect %q: %w", name, err)
		}
		if err := parent.Mkdir(name, 0o770); err != nil && !os.IsExist(err) {
			return nil, fmt.Errorf("fsafe: create %q: %w", name, err)
		}
		info, err = parent.Lstat(name)
		if err != nil {
			return nil, fmt.Errorf("fsafe: inspect created %q: %w", name, err)
		}
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, failure(FailureUnsafe, OperationValidateWorkspaceIdentity, fmt.Errorf("fsafe: %q must not be a symbolic link", name))
	}
	if !info.IsDir() {
		return nil, failure(FailureUnsafe, OperationValidateWorkspaceIdentity, fmt.Errorf("fsafe: %q is not a directory", name))
	}

	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, fmt.Errorf("fsafe: open %q: %w", name, err)
	}
	if err := sameRootDirectory(parent, name, info, child); err != nil {
		_ = child.Close()
		return nil, err
	}
	if err := setRootMode(child, mode, name); err != nil {
		_ = child.Close()
		return nil, err
	}
	if err := sameRootDirectory(parent, name, info, child); err != nil {
		_ = child.Close()
		return nil, err
	}
	return child, nil
}

func sameRootDirectory(parent *os.Root, name string, expected os.FileInfo, child *os.Root) error {
	anchored, err := child.Stat(".")
	if err != nil {
		return classifyFailure(OperationValidateWorkspaceIdentity, FailureTransient, fmt.Errorf("fsafe: inspect anchored %q: %w", name, err))
	}
	if !os.SameFile(expected, anchored) {
		return failure(FailureTransient, OperationValidateWorkspaceIdentity, fmt.Errorf("fsafe: %q changed during validation", name))
	}
	current, err := parent.Lstat(name)
	if err != nil {
		return classifyFailure(OperationValidateWorkspaceIdentity, FailureTransient, fmt.Errorf("fsafe: revalidate %q: %w", name, err))
	}
	if current.Mode()&os.ModeSymlink != 0 {
		return failure(FailureUnsafe, OperationValidateWorkspaceIdentity, fmt.Errorf("fsafe: %q became a symbolic link during validation", name))
	}
	if !os.SameFile(expected, current) {
		return failure(FailureUnsafe, OperationValidateWorkspaceIdentity, fmt.Errorf("fsafe: %q changed during validation", name))
	}
	return nil
}

func rejectWorkspaceTree(root *os.Root) error {
	err := fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == "." {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return failure(FailureUnsafe, OperationValidateWorkspaceIdentity, fmt.Errorf("workspace tree contains symbolic link at %q", path))
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return failure(FailureUnsafe, OperationValidateWorkspaceIdentity, fmt.Errorf("workspace tree contains special file at %q", path))
		}
		return nil
	})
	if err == nil {
		return nil
	}
	var typed *Failure
	if errors.As(err, &typed) {
		return err
	}
	return classifyFailure(OperationValidateWorkspaceIdentity, FailureTransient, fmt.Errorf("fsafe: inspect workspace tree: %w", err))
}

// Verify checks that the expected torrent content is a safe child of savePath
// and returns its cleaned logical absolute path with the bytes on disk.
func (v *Verifier) Verify(savePath string, expected ExpectedContent) (VerifiedContent, error) {
	if !expected.MultiFile && len(expected.Files) > 0 {
		if len(expected.Files) != 1 {
			return VerifiedContent{}, failure(FailureLayout, OperationVerifyManifest, errors.New("single-file manifest does not match candidate"))
		}
		saveRoot, err := v.resolveSaveRoot(savePath)
		if err != nil {
			return VerifiedContent{}, classifyCandidateRootFailure(err)
		}
		size, verifyErr := v.verifyManifest(saveRoot, expected.Files, expected.CheckExecutables)
		if verifyErr != nil {
			return VerifiedContent{}, verifyErr
		}
		candidate := filepath.Join(filepath.Clean(savePath), filepath.FromSlash(expected.Files[0].RelativePath))
		return VerifiedContent{Path: candidate, Size: size}, nil
	}

	candidatePath, candidate, info, err := v.inspectCandidate(savePath, expected.CandidateName)
	if err != nil {
		return VerifiedContent{}, err
	}
	if !expected.MultiFile {
		if !info.Mode().IsRegular() {
			return VerifiedContent{}, failure(FailureLayout, OperationInspectCandidate, errors.New("single-file candidate is not a regular file"))
		}
		if expected.CheckExecutables {
			if err := v.inspectExecutableFile(candidate, info); err != nil {
				return VerifiedContent{}, err
			}
		}
		return VerifiedContent{Path: candidatePath, Size: info.Size()}, nil
	}
	if !info.IsDir() {
		return VerifiedContent{}, failure(FailureLayout, OperationInspectCandidate, errors.New("multi-file candidate is not a directory"))
	}
	if len(expected.Files) == 0 {
		size, err := v.walkContent(candidate, expected.CheckExecutables, true)
		if err != nil {
			return VerifiedContent{}, err
		}
		return VerifiedContent{Path: candidatePath, Size: size}, nil
	}
	size, err := v.verifyManifest(candidate, expected.Files, false)
	if err != nil {
		return VerifiedContent{}, err
	}
	if expected.CheckExecutables {
		if _, err := v.walkContent(candidate, true, false); err != nil {
			return VerifiedContent{}, err
		}
	}
	return VerifiedContent{Path: candidatePath, Size: size}, nil
}

// InspectCandidate 检查 savePath/name 是否存在安全的普通文件或目录，
// 不应用种子内容结构约束。
func (v *Verifier) InspectCandidate(savePath, name string) (bool, error) {
	_, _, info, err := v.inspectCandidate(savePath, name)
	if err != nil {
		diagnostic := Diagnose(err)
		if diagnostic.Kind == FailureMissing && diagnostic.Operation == OperationInspectCandidate {
			return false, nil
		}
		return false, err
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return false, failure(FailureUnsafe, OperationInspectCandidate, errors.New("candidate is not a regular file or directory"))
	}
	return true, nil
}

func (v *Verifier) inspectCandidate(savePath, name string) (string, string, os.FileInfo, error) {
	if err := validateName(name); err != nil {
		return "", "", nil, failure(FailureUnsafe, OperationInspectCandidate, err)
	}
	saveRoot, err := v.resolveSaveRoot(savePath)
	if err != nil {
		return "", "", nil, classifyCandidateRootFailure(err)
	}
	candidatePath := filepath.Join(filepath.Clean(savePath), name)
	info, err := os.Lstat(candidatePath)
	if err != nil {
		return "", "", nil, classifyFailure(OperationInspectCandidate, FailureTransient, fmt.Errorf("fsafe: inspect candidate: %w", err))
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", "", nil, failure(FailureUnsafe, OperationInspectCandidate, errors.New("candidate must not be a symbolic link"))
	}
	candidate, err := filepath.EvalSymlinks(candidatePath)
	if err != nil {
		return "", "", nil, classifyFailure(OperationInspectCandidate, FailureTransient, fmt.Errorf("fsafe: resolve candidate: %w", err))
	}
	candidate = filepath.Clean(candidate)
	if !strictlyWithin(saveRoot, candidate) || !strictlyWithin(v.localRoot, candidate) {
		return "", "", nil, failure(FailureUnsafe, OperationResolveCandidate, errors.New("candidate escapes configured roots"))
	}
	resolvedInfo, err := os.Stat(candidate)
	if err != nil {
		return "", "", nil, classifyFailure(OperationInspectCandidate, FailureTransient, fmt.Errorf("fsafe: inspect resolved candidate: %w", err))
	}
	if !os.SameFile(info, resolvedInfo) {
		return "", "", nil, failure(FailureUnsafe, OperationInspectCandidate, errors.New("candidate changed during inspection"))
	}
	return candidatePath, candidate, resolvedInfo, nil
}

// UnknownContent is the verified shape of magnet content whose file-vs-folder
// kind is only known from the actual copy on disk.
type UnknownContent struct {
	Path      string
	Size      int64
	MultiFile bool
}

// VerifyUnknownType validates the candidate at savePath/name when the
// expected kind is unknown: a magnet carries no file metadata, so the staged
// tree itself decides whether the content is one file or a directory. Only a
// regular file or a directory is accepted; symlinks, root escapes, and
// FIFO/socket/device/special files are rejected, and the same safe-name
// validation, root confinement, and size measurement as Verify apply.
func (v *Verifier) VerifyUnknownType(savePath, name string) (UnknownContent, error) {
	candidatePath, candidate, info, err := v.inspectCandidate(savePath, name)
	if err != nil {
		return UnknownContent{}, err
	}
	if info.IsDir() {
		size, err := v.walkContent(candidate, true, true)
		if err != nil {
			return UnknownContent{}, err
		}
		return UnknownContent{Path: candidatePath, Size: size, MultiFile: true}, nil
	}
	if !info.Mode().IsRegular() {
		return UnknownContent{}, failure(FailureUnsafe, OperationInspectCandidate, errors.New("candidate is not a regular file or directory"))
	}
	if err := v.inspectExecutableFile(candidate, info); err != nil {
		return UnknownContent{}, err
	}
	return UnknownContent{Path: candidatePath, Size: info.Size(), MultiFile: false}, nil
}

// walkContent 拒绝链接和特殊文件，并按需要校验可执行文件或汇总大小。
func (v *Verifier) walkContent(root string, checkExecutables, measure bool) (int64, error) {
	var localRoot *os.Root
	defer func() {
		if localRoot != nil {
			_ = localRoot.Close()
		}
	}()
	var total int64
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 || !entry.Type().IsRegular() {
			return failure(FailureUnsafe, OperationMeasureContent, errors.New("content contains a symbolic link or special file"))
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return failure(FailureUnsafe, OperationMeasureContent, errors.New("content changed during inspection"))
		}
		if checkExecutables {
			if ExecutableFilename(name) {
				return ErrUnsafeExecutable
			}
			if info.Size() >= dosHeaderSize {
				if localRoot == nil {
					localRoot, err = os.OpenRoot(v.localRoot)
					if err != nil {
						return classifyFailure(OperationInspectExecutable, FailureTransient, err)
					}
				}
				if err := v.inspectPE(localRoot, name, info); err != nil {
					return err
				}
			}
		}
		if measure {
			total += info.Size()
		}
		return nil
	})
	if err != nil {
		var typed *Failure
		if errors.Is(err, ErrUnsafeExecutable) || errors.As(err, &typed) {
			return 0, err
		}
		return 0, classifyFailure(OperationMeasureContent, FailureTransient, fmt.Errorf("fsafe: measure content: %w", err))
	}
	return total, nil
}

func validManifestPath(relative string) bool {
	return relative != "" && !filepath.IsAbs(relative) && filepath.Clean(relative) == relative &&
		relative != "." && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) &&
		!strings.ContainsAny(relative, "\\\x00") && utf8.ValidString(relative) &&
		!strings.ContainsFunc(relative, unicode.IsControl)
}
func (v *Verifier) verifyManifest(root string, files []ExpectedFile, checkExecutables bool) (int64, error) {
	var total int64
	seen := make(map[string]struct{}, len(files))
	for _, expected := range files {
		relative := expected.RelativePath
		if !validManifestPath(relative) || expected.Size < 0 {
			return 0, failure(FailureUnsafe, OperationVerifyManifest, errors.New("manifest path or size is invalid"))
		}
		if _, ok := seen[relative]; ok {
			return 0, failure(FailureLayout, OperationVerifyManifest, errors.New("manifest contains duplicate path"))
		}
		seen[relative] = struct{}{}
		current := root
		parts := strings.Split(relative, string(filepath.Separator))
		for index, part := range parts {
			current = filepath.Join(current, part)
			info, err := os.Lstat(current)
			if err != nil {
				return 0, classifyFailure(OperationVerifyManifest, FailureTransient, fmt.Errorf("fsafe: inspect manifest path: %w", err))
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return 0, failure(FailureUnsafe, OperationVerifyManifest, errors.New("manifest path contains symbolic link"))
			}
			if index < len(parts)-1 && !info.IsDir() {
				return 0, failure(FailureLayout, OperationVerifyManifest, errors.New("manifest parent is not a directory"))
			}
			if index == len(parts)-1 {
				if !info.Mode().IsRegular() || info.Size() != expected.Size {
					return 0, failure(FailureLayout, OperationVerifyManifest, errors.New("manifest file is not an exact regular file"))
				}
				if checkExecutables {
					if err := v.inspectExecutableFile(current, info); err != nil {
						return 0, err
					}
				}
			}
		}
		if total > math.MaxInt64-expected.Size {
			return 0, failure(FailureLayout, OperationVerifyManifest, errors.New("manifest size overflows"))
		}
		total += expected.Size
	}
	return total, nil
}

// Delete safely removes verified torrent content beneath savePath. Direct child
// directories and regular files at any safe relative path are supported. A
// missing path is treated as already deleted after its roots are validated.
func (v *Verifier) Delete(contentPath, savePath string) error {
	if !filepath.IsAbs(savePath) || !filepath.IsAbs(contentPath) {
		return fmt.Errorf("fsafe: save and content paths must be absolute")
	}

	cleanSavePath := filepath.Clean(savePath)
	cleanContentPath := filepath.Clean(contentPath)
	root, evaluatedSavePath, err := v.openSaveRoot(cleanSavePath)
	if err != nil {
		return err
	}
	defer root.Close()

	relative, err := filepath.Rel(cleanSavePath, cleanContentPath)
	if err != nil || outsideRoot(relative) {
		relative, err = filepath.Rel(evaluatedSavePath, cleanContentPath)
	}
	if err != nil || !validManifestPath(relative) {
		return fmt.Errorf("fsafe: content escapes save root")
	}
	if err := safePlanComponents(evaluatedSavePath, relative); err != nil {
		return err
	}

	info, err := root.Lstat(relative)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("fsafe: inspect content: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("fsafe: content must not be a symbolic link")
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return fmt.Errorf("fsafe: content is not a regular file or directory")
	}
	if info.IsDir() && filepath.Dir(relative) != "." {
		return fmt.Errorf("fsafe: directory content must be a direct child of save root")
	}

	if info.IsDir() {
		if err := rejectSymlinkTree(filepath.Join(evaluatedSavePath, relative)); err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		err = root.RemoveAll(relative)
	} else {
		err = root.Remove(relative)
	}
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("fsafe: remove content: %w", err)
	}

	return nil
}

func rejectSymlinkTree(root string) error {
	return filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("fsafe: inspect deletion tree: %w", err)
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("fsafe: deletion tree contains symbolic link at %q", path)
		}
		return nil
	})
}

func (v *Verifier) openSaveRoot(savePath string) (*os.Root, string, error) {
	cleanSavePath := filepath.Clean(savePath)

	localRoot, err := os.OpenRoot(v.localRoot)
	if err != nil {
		return nil, "", fmt.Errorf("fsafe: open local root: %w", err)
	}
	defer localRoot.Close()

	evaluatedSavePath, err := filepath.EvalSymlinks(cleanSavePath)
	if err != nil {
		return nil, "", fmt.Errorf("fsafe: resolve save root: %w", err)
	}
	evaluatedSavePath = filepath.Clean(evaluatedSavePath)

	expectedInfo, err := os.Stat(evaluatedSavePath)
	if err != nil {
		return nil, "", fmt.Errorf("fsafe: inspect save root: %w", err)
	}
	if !expectedInfo.IsDir() {
		return nil, "", fmt.Errorf("fsafe: save root is not a directory")
	}

	relativeSavePath, err := filepath.Rel(v.localRoot, evaluatedSavePath)
	if err != nil || outsideRoot(relativeSavePath) {
		return nil, "", fmt.Errorf("fsafe: save root escapes local root")
	}
	saveRoot, err := localRoot.OpenRoot(relativeSavePath)
	if err != nil {
		return nil, "", fmt.Errorf("fsafe: open save root: %w", err)
	}
	anchoredInfo, err := saveRoot.Stat(".")
	if err != nil {
		_ = saveRoot.Close()
		return nil, "", fmt.Errorf("fsafe: inspect anchored save root: %w", err)
	}
	if !os.SameFile(expectedInfo, anchoredInfo) {
		_ = saveRoot.Close()
		return nil, "", fmt.Errorf("fsafe: save root changed during validation")
	}

	return saveRoot, evaluatedSavePath, nil
}

func (v *Verifier) resolveSaveRoot(savePath string) (string, error) {
	if !filepath.IsAbs(savePath) {
		return "", fmt.Errorf("fsafe: save root must be absolute")
	}
	cleanSavePath := filepath.Clean(savePath)

	evaluatedSavePath, err := filepath.EvalSymlinks(cleanSavePath)
	if err != nil {
		return "", fmt.Errorf("fsafe: resolve save root: %w", err)
	}
	evaluatedSavePath = filepath.Clean(evaluatedSavePath)

	info, err := os.Stat(evaluatedSavePath)
	if err != nil {
		return "", fmt.Errorf("fsafe: inspect save root: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("fsafe: save root is not a directory")
	}
	if !withinOrEqual(v.localRoot, evaluatedSavePath) {
		return "", fmt.Errorf("fsafe: save root escapes local root")
	}

	return evaluatedSavePath, nil
}

func validateName(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("fsafe: content name is not a safe path segment")
	}
	if !utf8.ValidString(name) {
		return fmt.Errorf("fsafe: content name is not valid UTF-8")
	}
	for _, r := range name {
		if r == '/' || r == '\\' || unicode.IsControl(r) {
			return fmt.Errorf("fsafe: content name is not a safe path segment")
		}
	}
	return nil
}

func withinOrEqual(root, path string) bool {
	relativePath, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return !outsideRoot(relativePath)
}

func strictlyWithin(root, path string) bool {
	relativePath, err := filepath.Rel(root, path)
	if err != nil || relativePath == "." {
		return false
	}
	return !outsideRoot(relativePath)
}

func outsideRoot(relativePath string) bool {
	return relativePath == ".." || strings.HasPrefix(relativePath, ".."+string(filepath.Separator))
}

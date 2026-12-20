package fsafe

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// ErrUnsafeExecutable 表示文件名或 PE 签名确认了可执行文件。
var ErrUnsafeExecutable = errors.New("fsafe: executable content")

// ExecutableFilename 检查已确认是文件的路径后缀。
func ExecutableFilename(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".exe", ".scr", ".com", ".msi", ".bat", ".cmd", ".ps1", ".vbs", ".lnk":
		return true
	default:
		return false
	}
}

const dosHeaderSize = 64

func (v *Verifier) inspectExecutableFile(name string, info os.FileInfo) error {
	if ExecutableFilename(name) {
		return ErrUnsafeExecutable
	}
	if info.Size() < dosHeaderSize {
		return nil
	}
	root, err := os.OpenRoot(v.localRoot)
	if err != nil {
		return classifyFailure(OperationInspectExecutable, FailureTransient, err)
	}
	defer root.Close()
	return v.inspectPE(root, name, info)
}

func (v *Verifier) inspectPE(root *os.Root, name string, info os.FileInfo) error {
	relative, err := filepath.Rel(v.localRoot, name)
	if err != nil || outsideRoot(relative) {
		return failure(FailureUnsafe, OperationInspectExecutable, ErrUnsafePath)
	}
	file, err := root.OpenFile(relative, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return classifyFailure(OperationInspectExecutable, FailureTransient, err)
	}
	defer file.Close()
	actual, err := file.Stat()
	if err != nil {
		return classifyFailure(OperationInspectExecutable, FailureTransient, err)
	}
	if !actual.Mode().IsRegular() || !os.SameFile(info, actual) {
		return failure(FailureUnsafe, OperationInspectExecutable, errors.New("content changed during inspection"))
	}
	var header [dosHeaderSize]byte
	if _, err := file.ReadAt(header[:], 0); err != nil {
		return classifyFailure(OperationInspectExecutable, FailureTransient, err)
	}
	if header[0] != 'M' || header[1] != 'Z' {
		return nil
	}
	// e_lfanew 指向 PE 签名；即使偏移很大也只读取四个字节。
	offset := int64(binary.LittleEndian.Uint32(header[0x3c:]))
	var signature [4]byte
	if offset > actual.Size()-int64(len(signature)) {
		return nil
	}
	if _, err := file.ReadAt(signature[:], offset); err != nil {
		return classifyFailure(OperationInspectExecutable, FailureTransient, err)
	}
	if signature == [4]byte{'P', 'E', 0, 0} {
		return ErrUnsafeExecutable
	}
	return nil
}

package fsafe

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestVerifyUnknownTypeRejectsExecutableSuffixes(t *testing.T) {
	verifier, root := newTestVerifier(t)
	for _, suffix := range []string{"ExE", "sCr", "COM", "msI", "bAt", "CmD", "pS1", "VbS", "LnK"} {
		t.Run(suffix, func(t *testing.T) {
			name := "episode.mp4." + suffix
			writeFile(t, filepath.Join(root, name), "content")
			if _, err := verifier.VerifyUnknownType(root, name); !errors.Is(err, ErrUnsafeExecutable) {
				t.Fatalf("verification error = %v, want unsafe executable", err)
			}
		})
	}
}

func TestVerifyUnknownTypeRequiresPEAtDOSOffset(t *testing.T) {
	verifier, root := newTestVerifier(t)
	for _, tc := range []struct {
		name      string
		offset    uint32
		signature string
		unsafe    bool
	}{
		{"ordinary-mz.mkv", 96, "PExx", false},
		{"out-of-range.mkv", 0xfffffff0, "PE\x00\x00", false},
		{"disguised.mkv", 96, "PE\x00\x00", true},
		{"overlapping-header.mkv", 4, "PE\x00\x00", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var content [100]byte
			copy(content[:], "MZ")
			binary.LittleEndian.PutUint32(content[0x3c:], tc.offset)
			if tc.offset <= uint32(len(content))-4 {
				copy(content[tc.offset:], tc.signature)
			}
			if err := os.WriteFile(filepath.Join(root, tc.name), content[:], 0o660); err != nil {
				t.Fatal(err)
			}
			got, err := verifier.VerifyUnknownType(root, tc.name)
			if tc.unsafe {
				if !errors.Is(err, ErrUnsafeExecutable) {
					t.Fatalf("verification error = %v, want unsafe executable", err)
				}
			} else if err != nil || got.Size != int64(len(content)) || got.MultiFile {
				t.Fatalf("ordinary MZ file = %+v, %v", got, err)
			}
		})
	}
}

func TestVerifyUnknownTypeDistinguishesDirectoriesAndUnsafePathsFromExecutables(t *testing.T) {
	verifier, root := newTestVerifier(t)
	folder := mkdir(t, filepath.Join(root, "season.EXE"))
	nested := mkdir(t, filepath.Join(folder, "bonus.CMD"))
	writeFile(t, filepath.Join(nested, "episode.mkv"), "video")
	got, err := verifier.VerifyUnknownType(root, "season.EXE")
	if err != nil || !got.MultiFile || got.Size != 5 {
		t.Fatalf("directory verification = %+v, %v", got, err)
	}
	mustSymlink(t, filepath.Join(nested, "episode.mkv"), filepath.Join(folder, "link.SCR"))
	if _, err := verifier.VerifyUnknownType(root, "season.EXE"); errors.Is(err, ErrUnsafeExecutable) || Diagnose(err).Kind != FailureUnsafe {
		t.Fatalf("symlink was not classified as an unsafe path: %v", err)
	}
}

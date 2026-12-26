package upload

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Findddx/pku-drive-cli/internal/apperr"
)

func TestTreeFingerprintRejectsChangedFileAndSymlinkParent(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "sub")
	path := filepath.Join(dir, "file")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	expected, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	opened, _, err := openFingerprint(path, expected)
	if err != nil {
		t.Fatal(err)
	}
	opened.Close()
	moved := filepath.Join(root, "old")
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	// The original inode would still match if any parent symlink were followed.
	if err := os.Symlink(moved, dir); err != nil {
		t.Fatal(err)
	}
	assertRefused := func() {
		t.Helper()
		file, _, err := openFingerprint(path, expected)
		if file != nil {
			file.Close()
			t.Fatalf("unexpectedly opened replaced source %s", path)
		}
		if apperr.ExitCode(err) != 6 {
			t.Fatalf("err=%v", err)
		}
	}
	assertRefused()
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertRefused()
}

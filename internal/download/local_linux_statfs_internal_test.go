//go:build linux && amd64

package download

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

const filesystemMagicEXT4 = 0xEF53

// statfsModeLyingOps returns host operations wrapped so that statfs reports the
// given filesystem magic while fstat reports fixed 0755 permission bits for
// every entry, mirroring fuseblk (ntfs-3g) behaviour: creation modes and chmod
// are ignored and a default 0755 is presented instead.
func statfsModeLyingOps(magic int64) localLinuxOps {
	ops := hostLocalLinuxOps
	ops.isFuseblk = func(int) bool { return magic == filesystemMagicFUSE }
	ops.statfs = func(fd int, buf *syscall.Statfs_t) error {
		*buf = syscall.Statfs_t{}
		buf.Type = magic
		return nil
	}
	hostFstat := ops.fstat
	ops.fstat = func(fd int, stat *syscall.Stat_t) error {
		if err := hostFstat(fd, stat); err != nil {
			return err
		}
		stat.Mode = stat.Mode&^0o7777 | 0o755
		return nil
	}
	return ops
}

func forceNamedTemporaryFallback(ops localLinuxOps) localLinuxOps {
	hostOpenat := ops.openat
	ops.openat = func(dirfd int, name string, flags int, mode uint32) (int, error) {
		if flags&oTmpfileLinux == oTmpfileLinux {
			return -1, syscall.EOPNOTSUPP
		}
		return hostOpenat(dirfd, name, flags, mode)
	}
	return ops
}

func TestValidTemporaryStatModePolicy(t *testing.T) {
	base := func() syscall.Stat_t {
		return syscall.Stat_t{
			Mode:  syscall.S_IFREG | 0o600,
			Uid:   uint32(os.Geteuid()),
			Nlink: 1,
			Size:  42,
		}
	}
	cases := []struct {
		name         string
		mutate       func(*syscall.Stat_t)
		modeEnforced bool
		want         bool
	}{
		{name: "mode 0600 enforced filesystem accepted", modeEnforced: true, want: true},
		{
			name:         "mode 0755 rejected on mode-trusting filesystem",
			mutate:       func(s *syscall.Stat_t) { s.Mode = syscall.S_IFREG | 0o755 },
			modeEnforced: true,
			want:         false,
		},
		{
			name:         "mode 0755 accepted on mode-ignoring filesystem",
			mutate:       func(s *syscall.Stat_t) { s.Mode = syscall.S_IFREG | 0o755 },
			modeEnforced: false,
			want:         true,
		},
		{
			name:         "mode 0600 accepted on mode-ignoring filesystem",
			modeEnforced: false,
			want:         true,
		},
		{
			name:         "special permission bits rejected even when relaxed",
			mutate:       func(s *syscall.Stat_t) { s.Mode = syscall.S_IFREG | 0o4755 },
			modeEnforced: false,
			want:         false,
		},
		{
			name:         "non-regular rejected even when relaxed",
			mutate:       func(s *syscall.Stat_t) { s.Mode = syscall.S_IFDIR | 0o755 },
			modeEnforced: false,
			want:         false,
		},
		{
			name:         "foreign owner rejected even when relaxed",
			mutate:       func(s *syscall.Stat_t) { s.Uid = uint32(os.Geteuid()) + 1 },
			modeEnforced: false,
			want:         false,
		},
		{
			name:         "unexpected link count rejected even when relaxed",
			mutate:       func(s *syscall.Stat_t) { s.Nlink = 2 },
			modeEnforced: false,
			want:         false,
		},
		{
			name:         "unexpected size rejected even when relaxed",
			mutate:       func(s *syscall.Stat_t) { s.Size = 43 },
			modeEnforced: false,
			want:         false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stat := base()
			if tc.mutate != nil {
				tc.mutate(&stat)
			}
			if got := validTemporaryStat(&stat, 1, 42, tc.modeEnforced); got != tc.want {
				t.Fatalf("validTemporaryStat(enforced=%v) = %v, want %v", tc.modeEnforced, got, tc.want)
			}
		})
	}
}

func TestFuseblkTemporaryWithUntrustworthyModePassesValidation(t *testing.T) {
	directory := t.TempDir()
	destination := filepath.Join(directory, "result.bin")
	ops := forceNamedTemporaryFallback(statfsModeLyingOps(filesystemMagicFUSE))
	target, err := openDownloadTargetWithOps(destination, false, ops, bytes.NewReader(make([]byte, 128)))
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	temporary := writeTemporary(t, target, []byte("download"))
	defer temporary.Close()
	if temporary.namedOrigin == "" {
		t.Fatal("test did not exercise named O_EXCL fallback")
	}
	if err := target.Install(temporary, int64(len("download"))); err != nil {
		t.Fatalf("install on mode-ignoring filesystem failed: %v", err)
	}
	data, err := os.ReadFile(destination)
	if err != nil || string(data) != "download" {
		t.Fatalf("destination=%q err=%v", data, err)
	}
}

func TestModeTrustingFilesystemStillRejectsNonPrivateTemporaryMode(t *testing.T) {
	directory := t.TempDir()
	destination := filepath.Join(directory, "result.bin")
	ops := statfsModeLyingOps(int64(filesystemMagicEXT4))
	target, err := openDownloadTargetWithOps(destination, false, ops, bytes.NewReader(make([]byte, 128)))
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	if _, err := target.CreateTemp(); !errors.Is(err, errUnsafeLocalEntry) {
		t.Fatalf("create temp err=%v, want unsafe local entry", err)
	}
	if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("destination was published: %v", err)
	}
	assertNoDownloadStagingEntries(t, directory)
}

func TestRelaxedModeStillDetectsTemporaryLinkCountChange(t *testing.T) {
	directory := t.TempDir()
	destination := filepath.Join(directory, "result.bin")
	ops := forceNamedTemporaryFallback(statfsModeLyingOps(filesystemMagicFUSE))
	target, err := openDownloadTargetWithOps(destination, false, ops, bytes.NewReader(make([]byte, 128)))
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	temporary := writeTemporary(t, target, []byte("download"))
	defer temporary.Close()
	if err := os.Link(filepath.Join(directory, temporary.namedOrigin), filepath.Join(directory, "extra-link")); err != nil {
		t.Fatal(err)
	}
	if err := temporary.ValidateForWrite(); !errors.Is(err, errTemporaryChanged) {
		t.Fatalf("validate err=%v, want temporary changed", err)
	}
	if err := target.Install(temporary, int64(len("download"))); !errors.Is(err, errTemporaryChanged) {
		t.Fatalf("install err=%v, want temporary changed", err)
	}
	if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("destination was published after link count change: %v", err)
	}
}

func TestMountModeExceptions(t *testing.T) {
	for _, tc := range []struct {
		name     string
		magic    int64
		fuseblk  bool
		statErr  error
		expected filesystemPolicy
	}{
		{"ntfs3", filesystemMagicNTFS3, false, nil, filesystemPolicy{mountModes: true}},
		{"fuseblk", filesystemMagicFUSE, true, nil, filesystemPolicy{mountModes: true}},
		{"ordinary FUSE", filesystemMagicFUSE, false, nil, filesystemPolicy{}},
		{"unknown filesystem", 0, true, nil, filesystemPolicy{}},
		{"statfs failed", filesystemMagicVFAT, false, syscall.EIO, filesystemPolicy{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ops := localLinuxOps{
				statfs: func(fd int, stat *syscall.Statfs_t) error {
					stat.Type = tc.magic
					return tc.statErr
				},
				isFuseblk: func(fd int) bool { return tc.fuseblk },
			}
			if got := targetFilesystem(1, ops); got != tc.expected {
				t.Fatalf("policy = %+v, want %+v", got, tc.expected)
			}
		})
	}
}

func TestTemporaryModeChangeOnMountRejected(t *testing.T) {
	directory := t.TempDir()
	destination := filepath.Join(directory, "result.bin")
	ops := forceNamedTemporaryFallback(statfsModeLyingOps(filesystemMagicEXFAT))
	target, err := openDownloadTargetWithOps(destination, false, ops, bytes.NewReader(make([]byte, 128)))
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	temporary := writeTemporary(t, target, []byte("download"))
	defer temporary.Close()
	target.ops.fstat = func(fd int, stat *syscall.Stat_t) error {
		err := ops.fstat(fd, stat)
		stat.Mode |= 0o022
		return err
	}
	if err := target.Install(temporary, int64(len("download"))); !errors.Is(err, errTemporaryChanged) {
		t.Fatalf("install err=%v, want temporary changed", err)
	}
	if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("destination was published after mode change: %v", err)
	}
}

func TestMatchFuseblkUsesExactMountIDAndType(t *testing.T) {
	mounts := "120 10 8:1 / /mnt/a rw shared:1 - fuseblk /dev/a rw\n" +
		"12 10 8:2 / /mnt/b rw - fuse.sshfs fuseblk rw\n" +
		"13 10 8:3 / /mnt/c rw - fuseblk-other /dev/c rw\n"
	for _, id := range []string{"120", "12", "13", "14", ""} {
		if got := matchFuseblk("pos:\t0\nmnt_id:\t"+id+"\n", strings.NewReader(mounts)); got != (id == "120") {
			t.Fatalf("mount %q matched = %v", id, got)
		}
	}
}

func TestFATPublicationWithoutHardLinks(t *testing.T) {
	for _, tc := range []struct {
		name        string
		magic       int64
		overwrite   bool
		race        bool
		exchangeErr error
		wantErr     error
		wantData    string
	}{
		{"vfat", filesystemMagicVFAT, false, false, nil, nil, "download"},
		{"exfat", filesystemMagicEXFAT, false, false, nil, nil, "download"},
		{"racing target", filesystemMagicVFAT, false, true, nil, ErrDestinationExists, "racer"},
		{"atomic exchange", filesystemMagicVFAT, true, false, nil, nil, "download"},
		{"no exchange support", filesystemMagicEXFAT, true, false, syscall.EINVAL, syscall.EINVAL, "original"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			destination := filepath.Join(directory, "result.bin")
			if tc.overwrite {
				if err := os.WriteFile(destination, []byte("original"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ops := forceNamedTemporaryFallback(statfsModeLyingOps(tc.magic))
			ops.linkFD = func(int, int, string) error {
				t.Error("FAT publication attempted to create a hard link")
				return syscall.EPERM
			}
			if tc.exchangeErr != nil {
				ops.renameExchange = func(int, string, int, string) error { return tc.exchangeErr }
			}
			target, err := openDownloadTargetWithOps(destination, tc.overwrite, ops, bytes.NewReader(make([]byte, 128)))
			if err != nil {
				t.Fatal(err)
			}
			defer target.Close()
			temporary := writeTemporary(t, target, []byte("download"))
			defer temporary.Close()
			if tc.race {
				if err := os.WriteFile(destination, []byte("racer"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := target.Install(temporary, int64(len("download"))); !errors.Is(err, tc.wantErr) {
				t.Fatalf("install err=%v, want %v", err, tc.wantErr)
			}
			if err := temporary.Close(); err != nil {
				t.Fatal(err)
			}
			assertNoDownloadStagingEntries(t, directory)
			data, err := os.ReadFile(destination)
			if err != nil || string(data) != tc.wantData {
				t.Fatalf("destination=%q err=%v", data, err)
			}
		})
	}
}

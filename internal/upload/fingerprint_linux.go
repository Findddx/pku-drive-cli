//go:build linux

// Package upload provides safe local primitives used by upload workflows.
package upload

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/Findddx/pku-drive-cli/internal/apperr"
)

const (
	oPath                 = 0x200000
	sliceSize             = 200 * 1024
	fingerprintBufferSize = 4 * 1024 * 1024
)

// Fingerprint identifies an opened local file and records the checksums needed
// by the upload protocol.
type Fingerprint struct {
	Device   uint64 `json:"device"`
	Inode    uint64 `json:"inode"`
	Size     int64  `json:"size"`
	MtimeNS  int64  `json:"mtime_ns"`
	MD5      string `json:"md5"`
	SliceMD5 string `json:"slice_md5"`
	CRC32    string `json:"crc32"`
}

// OpenFingerprint opens path without following its final symlink, fingerprints
// that exact regular-file descriptor in one pass, and returns it rewound.
func OpenFingerprint(path string) (*os.File, Fingerprint, error) {
	return openFingerprint(path, nil)
}

// openTreePath refuses symlinks in every path component. The caller supplies
// an absolute, cleaned path and the access flags for the final component.
func openTreePath(path string, flags int) (int, error) {
	const dirFlags = oPath | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return -1, syscall.EINVAL
	}
	if path == "/" {
		return syscall.Open(path, flags|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	}
	fd, err := syscall.Open("/", dirFlags, 0)
	if err != nil {
		return -1, err
	}
	parts := strings.Split(path[1:], "/")
	for i, part := range parts {
		mode := dirFlags
		if i == len(parts)-1 {
			mode = flags | syscall.O_NOFOLLOW | syscall.O_CLOEXEC
		}
		next, err := syscall.Openat(fd, part, mode, 0)
		_ = syscall.Close(fd)
		if err != nil {
			return -1, err
		}
		fd = next
	}
	return fd, nil
}

// ReadTreeDirectory inspects entries relative to the actual directory
// descriptor. O_PATH lets us identify symlinks and special files without
// opening their targets or waiting for a writer on a FIFO.
func ReadTreeDirectory(path string, expected os.FileInfo) ([]os.FileInfo, error) {
	fd, err := openTreePath(path, syscall.O_RDONLY|syscall.O_DIRECTORY)
	if err != nil {
		return nil, err
	}
	dir := os.NewFile(uintptr(fd), path)
	defer dir.Close()
	info, err := dir.Stat()
	if err != nil || !os.SameFile(expected, info) {
		return nil, fmt.Errorf("upload directory changed during traversal")
	}
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	items := make([]os.FileInfo, 0, len(names))
	for _, name := range names {
		childFD, err := syscall.Openat(fd, name, oPath|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if err != nil {
			return nil, err
		}
		child := os.NewFile(uintptr(childFD), name)
		info, err := child.Stat()
		_ = child.Close()
		if err != nil {
			return nil, err
		}
		items = append(items, info)
	}
	return items, nil
}

func openFingerprint(path string, expected os.FileInfo) (*os.File, Fingerprint, error) {
	var fd int
	var err error
	const flags = syscall.O_RDONLY | syscall.O_NONBLOCK
	if expected == nil {
		fd, err = syscall.Open(path, flags|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	} else {
		fd, err = openTreePath(path, flags)
	}
	if err != nil {
		return nil, Fingerprint{}, localError("open upload file", err)
	}
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		_ = syscall.Close(fd)
		return nil, Fingerprint{}, localError("open upload file", fmt.Errorf("could not create file handle"))
	}
	fail := func(op string, err error) (*os.File, Fingerprint, error) {
		_ = file.Close()
		return nil, Fingerprint{}, localError(op, err)
	}

	var stat syscall.Stat_t
	if err := syscall.Fstat(fd, &stat); err != nil {
		return fail("inspect upload file", err)
	}
	if stat.Mode&syscall.S_IFMT != syscall.S_IFREG {
		return fail("inspect upload file", fmt.Errorf("not a regular file"))
	}
	if expected != nil {
		info, err := file.Stat()
		if err != nil || !os.SameFile(expected, info) || expected.Size() != info.Size() || !expected.ModTime().Equal(info.ModTime()) {
			return fail("inspect upload file", fmt.Errorf("file changed since tree traversal"))
		}
	}

	fullMD5 := md5.New()
	sliceMD5 := md5.New()
	crc := crc32.NewIEEE()
	prefix := &prefixHashWriter{hash: sliceMD5, remaining: sliceSize}
	// Hide os.File's WriterTo method so CopyBuffer uses the large caller-owned
	// buffer. This materially reduces read syscall latency on the shared campus
	// storage that holds multi-gigabyte upload sources.
	reader := struct{ io.Reader }{Reader: file}
	bufferSize := min(int64(fingerprintBufferSize), max(1, stat.Size))
	if _, err := io.CopyBuffer(io.MultiWriter(fullMD5, crc, prefix), reader, make([]byte, bufferSize)); err != nil {
		return fail("fingerprint upload file", err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return fail("rewind upload file", err)
	}

	return file, Fingerprint{
		Device:   uint64(stat.Dev),
		Inode:    stat.Ino,
		Size:     stat.Size,
		MtimeNS:  stat.Mtim.Nano(),
		MD5:      upperHex(fullMD5.Sum(nil)),
		SliceMD5: upperHex(sliceMD5.Sum(nil)),
		CRC32:    upperHex(crc.Sum(nil)),
	}, nil
}

// Unchanged reports whether file still has the identity and metadata captured
// by the fingerprint. It inspects the supplied descriptor, not a pathname.
func (f Fingerprint) Unchanged(file *os.File) (bool, error) {
	if file == nil {
		return false, localError("inspect upload file", fmt.Errorf("missing file descriptor"))
	}
	var stat syscall.Stat_t
	if err := syscall.Fstat(int(file.Fd()), &stat); err != nil {
		return false, localError("inspect upload file", err)
	}
	return uint64(stat.Dev) == f.Device && stat.Ino == f.Inode && stat.Size == f.Size && stat.Mtim.Nano() == f.MtimeNS, nil
}

type prefixHashWriter struct {
	hash      hash.Hash
	remaining int
}

func (w *prefixHashWriter) Write(p []byte) (int, error) {
	if len(p) <= w.remaining {
		_, _ = w.hash.Write(p)
		w.remaining -= len(p)
	} else if w.remaining > 0 {
		_, _ = w.hash.Write(p[:w.remaining])
		w.remaining = 0
	}
	return len(p), nil
}

func upperHex(value []byte) string {
	encoded := make([]byte, hex.EncodedLen(len(value)))
	hex.Encode(encoded, value)
	for i, b := range encoded {
		if b >= 'a' && b <= 'f' {
			encoded[i] -= 'a' - 'A'
		}
	}
	return string(encoded)
}

func localError(op string, err error) error {
	return apperr.Wrap(apperr.Local, op, "local file operation failed", err)
}

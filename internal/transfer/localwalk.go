package transfer

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"unicode/utf8"

	"github.com/Findddx/pku-drive-cli/internal/apperr"
	"github.com/Findddx/pku-drive-cli/internal/upload"
)

// localFile is one regular file collected from the local tree.
type localFile struct {
	Relative string
	Absolute string
	Info     os.FileInfo
}

// localEntryKind classifies one local directory entry.
type localEntryKind int

const (
	localEntryFile localEntryKind = iota
	localEntryDirectory
	localEntrySymlink
	localEntryUnsupported
)

// classifyLocalEntry is a pure function deciding whether a directory entry is
// a file, a directory, a symlink, or an unsupported non-regular entry. It is
// kept separate so device/fifo branches can be unit tested without privileged
// mknod.
func classifyLocalEntry(typ fs.FileMode) (kind localEntryKind, err error) {
	switch {
	case typ&fs.ModeSymlink != 0:
		return localEntrySymlink, nil
	case typ.IsRegular():
		return localEntryFile, nil
	case typ.IsDir():
		return localEntryDirectory, nil
	case typ&fs.ModeSocket != 0 || typ&fs.ModeNamedPipe != 0 || typ&fs.ModeDevice != 0:
		return localEntryUnsupported, localWalkError("unsupported local entry (socket, pipe, or device)")
	default:
		return localEntryUnsupported, localWalkError("unsupported local entry type")
	}
}

func localWalkError(message string) error {
	return apperr.Wrap(apperr.Local, "walk local tree", message, errors.New("local tree cannot be transferred"))
}

// walkLocalFiles collects regular files and records each file's identity so
// it can be checked again when its upload starts. Only incidental symlinks
// are skipped. The explicitly selected root must be a real directory or file.
func walkLocalFiles(ctx context.Context, root string) ([]localFile, []Skipped, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, apperr.Wrap(apperr.Interrupted, "walk local tree", "interrupted", err)
	}
	info, err := os.Lstat(root)
	if err != nil {
		return nil, nil, apperr.Wrap(apperr.Local, "walk local tree", "local path cannot be inspected", err)
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, nil, apperr.Wrap(apperr.Local, "walk local tree", "resolve local path", err)
	}
	files := make([]localFile, 0)
	skipped := make([]Skipped, 0)
	var walk func(string, string, os.FileInfo) error
	walk = func(path, relative string, entry os.FileInfo) error {
		if err := ctx.Err(); err != nil {
			return apperr.Wrap(apperr.Interrupted, "walk local tree", "interrupted", err)
		}
		kind, err := classifyLocalEntry(entry.Mode())
		if err != nil {
			return err
		}
		switch kind {
		case localEntrySymlink:
			if relative == "" {
				return localWalkError("local path is a symbolic link")
			}
			skipped = append(skipped, Skipped{Path: relative, Reason: SkipSymlink})
		case localEntryDirectory:
			children, err := upload.ReadTreeDirectory(path, entry)
			if err != nil {
				return apperr.Wrap(apperr.Local, "walk local tree", "cannot read upload directory", err)
			}
			for _, child := range children {
				if err := walk(filepath.Join(path, child.Name()), filepath.Join(relative, child.Name()), child); err != nil {
					return err
				}
			}
		case localEntryFile:
			if relative == "" {
				relative = filepath.Base(path)
			}
			// JSON would silently replace malformed byte sequences, potentially
			// collapsing distinct Linux names onto the same remote target.
			if !utf8.ValidString(relative) {
				return localWalkError("upload path is not valid UTF-8")
			}
			files = append(files, localFile{Relative: relative, Absolute: path, Info: entry})
		}
		return nil
	}
	if err := walk(abs, "", info); err != nil {
		return nil, nil, err
	}
	sortLocalFiles(files)
	sortSkipped(skipped)
	return files, skipped, nil
}

func sortLocalFiles(files []localFile) {
	sort.SliceStable(files, func(i, j int) bool { return files[i].Relative < files[j].Relative })
}

func sortSkipped(skipped []Skipped) {
	sort.SliceStable(skipped, func(i, j int) bool { return skipped[i].Path < skipped[j].Path })
}

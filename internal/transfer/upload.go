package transfer

import (
	"context"
	"errors"
	"math"
	"os"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/Findddx/pku-drive-cli/internal/apperr"
	"github.com/Findddx/pku-drive-cli/internal/remote"
	"github.com/Findddx/pku-drive-cli/internal/upload"
)

// RemoteDirs is the remote directory face required for recursive uploads
// (satisfied by *remote.Service).
type RemoteDirs interface {
	PrepareUploadDirectories(context.Context, []string) (map[string]remote.UploadDirectory, error)
}

// BatchUploader is the per-file upload face (satisfied by *upload.Uploader).
type BatchUploader interface {
	PutTreeFile(ctx context.Context, localPath string, expected os.FileInfo, target remote.UploadTarget,
		overwrite bool, progress upload.Progress) (upload.Result, error)
}

// UploadTree uploads the whole local tree (or single file) at localDir below
// remotePath. Phase one serially creates directories in ascending depth order
// and indexes their children. Phase two uses a file worker pool. The report's
// Completed and Skipped slices are sorted by relative path and never nil.
func UploadTree(ctx context.Context, dirs RemoteDirs, uploader BatchUploader,
	localDir, remotePath string, opts Options, progress upload.Progress) (report UploadReport, err error) {
	report = UploadReport{Completed: make([]CompletedUpload, 0), Skipped: make([]Skipped, 0)}
	defer sortUploadReport(&report)
	normalized, err := remote.Normalize(remotePath)
	if err != nil {
		return report, err
	}
	if normalized == "/" {
		return report, apperr.Wrap(apperr.Usage, "upload tree", "remote root is virtual", errors.New("refusing to upload into the virtual root"))
	}
	if !utf8.ValidString(normalized) {
		return report, apperr.Wrap(apperr.Usage, "upload tree", "invalid remote path", errors.New("invalid UTF-8"))
	}
	if ctx == nil {
		ctx = context.Background()
	}

	files, skipped, err := walkLocalFiles(ctx, localDir)
	if err != nil {
		return report, err
	}
	report.Skipped = skipped
	if len(files) == 0 {
		if progress != nil {
			progress.Started(0)
			progress.Finished()
		}
		return report, nil
	}

	// Phase one: directories in ascending depth, then lexical order. Missing
	// parents are created by Mkdir's reconciliation discipline; empty local
	// directories produce no entry here and are never created remotely.
	directorySet := make(map[string]struct{})
	for _, file := range files {
		dir := parentDirectory(file.Relative)
		for dir != "" {
			if _, seen := directorySet[dir]; seen {
				break
			}
			directorySet[dir] = struct{}{}
			dir = parentDirectory(dir)
		}
	}
	directories := make([]string, 1, len(directorySet)+1)
	directories[0] = normalized
	for dir := range directorySet {
		directories = append(directories, normalized+"/"+dir)
	}
	sort.Slice(directories, func(i, j int) bool {
		depthI, depthJ := strings.Count(directories[i], "/"), strings.Count(directories[j], "/")
		if depthI != depthJ {
			return depthI < depthJ
		}
		return directories[i] < directories[j]
	})
	plans, err := dirs.PrepareUploadDirectories(ctx, directories)
	if err != nil {
		return report, err
	}

	// Phase two: skip existing files before dispatch, so the progress total
	// counts only the files which will actually be uploaded.
	var mu sync.Mutex
	fileProgress := &treeProgress{parent: progress}
	tasks := make([]func(context.Context) error, 0, len(files))
	var total int64
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return report, apperr.Wrap(apperr.Interrupted, "upload tree", "interrupted", err)
		}
		path := normalized + "/" + file.Relative
		plan := plans[parentDirectory(path)]
		if plan.ID == "" {
			return report, apperr.Wrap(apperr.Remote, "upload tree", "missing directory ID", errors.New("invalid upload plan"))
		}
		name := baseName(file.Relative)
		target := remote.UploadTarget{RemotePath: path, ParentID: plan.ID, Name: name}
		if existing, found := plan.Children[name]; found {
			if existing.Type != "file" || existing.ID == "" || opts.Overwrite && existing.Rev == "" {
				return report, apperr.Wrap(apperr.Remote, "upload tree", "remote conflict: "+path, errors.New("invalid overwrite target"))
			}
			if !opts.Overwrite {
				report.Skipped = append(report.Skipped, Skipped{Path: file.Relative, Reason: SkipExists})
				continue
			}
			target.Existing = &existing
		}
		size := file.Info.Size()
		if size < 0 || size > math.MaxInt64-total {
			return report, localWalkError("invalid total upload size")
		}
		total += size
		tasks = append(tasks, func(taskCtx context.Context) error {
			result, err := uploader.PutTreeFile(taskCtx, file.Absolute, file.Info, target, opts.Overwrite, fileProgress)
			if err != nil {
				return err
			}
			mu.Lock()
			report.Completed = append(report.Completed, CompletedUpload{Relative: file.Relative, Result: result})
			mu.Unlock()
			return nil
		})
	}
	if progress != nil {
		progress.Started(total)
	}
	poolErr := runPool(ctx, opts.Jobs, tasks)
	if poolErr != nil {
		if errors.Is(poolErr, context.Canceled) || errors.Is(poolErr, context.DeadlineExceeded) {
			poolErr = apperr.Wrap(apperr.Interrupted, "upload tree", "interrupted", poolErr)
		}
		if len(report.Completed) > 0 {
			poolErr = partialTreeError(poolErr, len(report.Completed), "upload", "remote")
		}
		return report, poolErr
	}
	if progress != nil {
		progress.Finished()
	}
	return report, nil
}

func sortUploadReport(report *UploadReport) {
	sort.SliceStable(report.Completed, func(i, j int) bool { return report.Completed[i].Relative < report.Completed[j].Relative })
	sortSkipped(report.Skipped)
}

func parentDirectory(relative string) string {
	if index := strings.LastIndex(relative, "/"); index >= 0 {
		return relative[:index]
	}
	return ""
}

func baseName(relative string) string {
	if index := strings.LastIndex(relative, "/"); index >= 0 {
		return relative[index+1:]
	}
	return relative
}

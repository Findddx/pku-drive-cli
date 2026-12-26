package transfer

import (
	"context"
	"errors"
	"math"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/Findddx/pku-drive-cli/internal/anyshare"
	"github.com/Findddx/pku-drive-cli/internal/apperr"
	"github.com/Findddx/pku-drive-cli/internal/download"
	"github.com/Findddx/pku-drive-cli/internal/remote"
)

// RemoteTree is the remote traversal face required for recursive downloads
// (satisfied by *remote.Service).
type RemoteTree interface {
	WalkFiles(ctx context.Context, root string) ([]anyshare.Item, error)
}

// BatchDownloader is the per-file download face (satisfied by
// *download.Downloader).
type BatchDownloader interface {
	GetAt(ctx context.Context, item anyshare.Item, root *download.DestinationRoot,
		relativePath string, overwrite bool, progress download.Progress) (download.Result, error)
}

// DownloadTree downloads the whole file tree at remotePath below the existing
// localDir. The first file error stops the batch and returns the completed
// portion with that first error (apperr-classified). Local relative paths are
// the WalkFiles entry paths with the "<root>/" prefix removed. The report's
// Completed and Skipped slices are sorted by relative path and never nil.
func DownloadTree(ctx context.Context, tree RemoteTree, downloader BatchDownloader,
	remotePath, localDir string, opts Options, progress download.Progress) (report DownloadReport, err error) {
	report = DownloadReport{Completed: make([]CompletedDownload, 0), Skipped: make([]Skipped, 0)}
	defer sortReport(&report)
	normalized, err := remote.Normalize(remotePath)
	if err != nil {
		return report, err
	}
	if normalized == "/" {
		return report, apperr.Wrap(apperr.Usage, "download tree", "remote root is virtual", errors.New("refusing to walk the entire document store"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if localDir == "" {
		return report, apperr.Wrap(apperr.Local, "download tree", "missing destination directory", errors.New("empty destination"))
	}
	root, err := download.OpenDestinationRoot(localDir)
	if err != nil {
		return report, apperr.Wrap(apperr.Local, "download tree", "open destination directory", err)
	}
	defer func() { _ = root.Close() }()

	items, err := tree.WalkFiles(ctx, normalized)
	if err != nil {
		return report, err
	}

	// Preflight before starting workers so skipped files never contribute to
	// the transfer total. GetAt rechecks the target when opening it.
	prefix := normalized + "/"
	var total int64
	var mu sync.Mutex
	fileProgress := &treeProgress{parent: progress}
	tasks := make([]func(context.Context) error, 0, len(items))
	for i := range items {
		if err := ctx.Err(); err != nil {
			return report, apperr.Wrap(apperr.Interrupted, "download tree", "interrupted", err)
		}
		item := &items[i]
		relative := strings.TrimPrefix(item.Path, prefix)
		if item.Path == normalized && len(items) == 1 {
			relative = path.Base(item.Path)
		} else if relative == item.Path {
			return report, apperr.Wrap(apperr.Remote, "download tree", "invalid remote path", errors.New("file outside requested tree"))
		}
		if err := root.Preflight(relative, opts.Overwrite); err != nil {
			if !opts.Overwrite && errors.Is(err, download.ErrDestinationExists) {
				report.Skipped = append(report.Skipped, Skipped{Path: relative, Reason: SkipExists})
				continue
			}
			return report, apperr.Wrap(apperr.Local, "download tree", "preflight destination", err)
		}
		if item.Size < 0 || item.Size > math.MaxInt64-total {
			return report, apperr.Wrap(apperr.Remote, "download tree", "total transfer size is invalid", errors.New("invalid size or overflow"))
		}
		total += item.Size
		tasks = append(tasks, func(taskCtx context.Context) error {
			result, err := downloader.GetAt(taskCtx, *item, root, relative, opts.Overwrite, fileProgress)
			if err != nil {
				return err
			}
			mu.Lock()
			report.Completed = append(report.Completed, CompletedDownload{Relative: relative, RemotePath: item.Path, Result: result})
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
			poolErr = apperr.Wrap(apperr.Interrupted, "download tree", "interrupted", poolErr)
		}
		if len(report.Completed) > 0 {
			poolErr = partialTreeError(poolErr, len(report.Completed), "download", "destination")
		}
		return report, poolErr
	}
	if progress != nil {
		progress.Finished()
	}
	return report, nil
}

// makeTasks adapts an index closure into a task slice for runPool.
func makeTasks(count int, makeTask func(index int) func(context.Context) error) []func(context.Context) error {
	result := make([]func(context.Context) error, count)
	for index := 0; index < count; index++ {
		result[index] = makeTask(index)
	}
	return result
}

func sortReport(report *DownloadReport) {
	sort.SliceStable(report.Completed, func(i, j int) bool { return report.Completed[i].Relative < report.Completed[j].Relative })
	sortSkipped(report.Skipped)
}

// partialTreeError preserves the first error's category while reporting how
// many files completed before the stop, following the sharelink
// partialDownloadError message style.
func partialTreeError(cause error, completed int, verb, where string) error {
	category := apperr.Network
	var appErr *apperr.Error
	if errors.As(cause, &appErr) && appErr != nil {
		category = appErr.Category
	}
	message := verb + " stopped after " + strconv.Itoa(completed) + " completed file(s); completed files remain in " + where
	return apperr.Wrap(category, verb+" tree", message, cause)
}

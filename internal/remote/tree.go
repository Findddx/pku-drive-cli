package remote

import (
	"context"
	"errors"

	"github.com/Findddx/pku-drive-cli/internal/anyshare"
	"github.com/Findddx/pku-drive-cli/internal/apperr"
)

// WalkFiles returns every file at or below root (the root itself when it is a
// file), each entry carrying its visible path. The order is deterministic:
// depth-first with same-level entries in lexical name order. The virtual root
// "/" is rejected; file/directory type anomalies and files lacking an ID or
// revision are Remote errors (downloads validate Rev, see
// downloader.validateDownloadItem). Two same-named entries within one listing
// (a file/directory name collision) are a Remote conflict error, matching the
// resolver exactChild discipline; the client never guesses a deduplication.
// The implementation reuses the package resolver: every directory is listed
// exactly once through childrenAt (pagination merged by the Documents client),
// and a first-level entry-document-library root goes through the
// isDirectory(item, library=true) special case.
func (s *Service) WalkFiles(ctx context.Context, root string) ([]anyshare.Item, error) {
	normalized, err := Normalize(root)
	if err != nil {
		return nil, err
	}
	if normalized == "/" {
		return nil, apperr.Wrap(apperr.Usage, "walk files", "remote root is virtual", errors.New("cannot walk the virtual root"))
	}
	if err := ctx.Err(); err != nil {
		return nil, apperr.Wrap(apperr.Interrupted, "walk files", "interrupted", err)
	}
	r := s.resolver()
	if err := r.ready(); err != nil {
		return nil, err
	}
	item, err := r.resolve(ctx, normalized)
	if err != nil {
		return nil, err
	}
	files := make([]anyshare.Item, 0)
	if err := r.walkCollect(ctx, item, len(pathParts(normalized)) == 1, &files); err != nil {
		return nil, err
	}
	return files, nil
}

// walkCollect appends the files at or below item to files in depth-first
// lexical order. library marks a first-level entry document library, whose
// type is the library type rather than "directory".
func (r *resolver) walkCollect(ctx context.Context, item anyshare.Item, library bool, files *[]anyshare.Item) error {
	if err := ctx.Err(); err != nil {
		return apperr.Wrap(apperr.Interrupted, "walk files", "interrupted", err)
	}
	if !library && item.Type == "file" {
		if itemID(item) == "" || item.Rev == "" || item.Size < 0 {
			return remoteError("walk files", "remote file identity is incomplete", nil)
		}
		*files = append(*files, item)
		return nil
	}
	if !isDirectory(item, library) {
		return remoteError("walk files", "remote object type is not a file or directory", nil)
	}
	// The resolver already knows the ancestors used to reach the requested
	// subtree. Reject back edges and aliases instead of repeatedly walking a
	// cached listing, which could expand a cycle indefinitely.
	id := itemID(item)
	if _, visited := r.children[id]; id == "" || visited {
		return remoteError("walk files", "missing or repeated remote directory ID", nil)
	}
	children, err := r.childrenAt(ctx, id)
	if err != nil {
		return err
	}
	// Keep the visited key, but let the listing be reclaimed after this
	// subtree. childrenAt already sorted names, so duplicates are adjacent.
	r.children[id] = nil
	for index, child := range children {
		if validBaseName(child.Name) != nil {
			return remoteError("walk files", "invalid remote entry name", nil)
		}
		if index > 0 && children[index-1].Name == child.Name {
			return remoteConflict("walk files", item.Path)
		}
	}
	for _, child := range children {
		child = visibleItem(child, item.Path+"/"+child.Name)
		if err := r.walkCollect(ctx, child, false, files); err != nil {
			return err
		}
	}
	return nil
}

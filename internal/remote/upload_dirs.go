package remote

import (
	"context"
	"strings"

	"github.com/Findddx/pku-drive-cli/internal/anyshare"
)

// UploadDirectory binds the children used for skip/overwrite decisions to the
// same parent ID used for writes. It is scoped to one upload's planning phase.
type UploadDirectory struct {
	ID       string
	Children map[string]anyshare.Item
}

// PrepareUploadDirectories accepts the destination followed by its required
// subdirectories in parent-first order. Resolve the destination once, then use
// each directory's listing both for uploads and for planning its children.
func (s *Service) PrepareUploadDirectories(ctx context.Context, paths []string) (map[string]UploadDirectory, error) {
	plans := make(map[string]UploadDirectory, len(paths))
	seen := make(map[string]bool, len(paths))
	r := s.resolver()
	for i, path := range paths {
		normalized, err := Normalize(path)
		if err != nil || normalized != path || normalized == "/" {
			return nil, invalidPath("invalid upload directory")
		}
		var dir anyshare.Item
		if i == 0 {
			dir, err = s.Mkdir(ctx, path, true)
		} else {
			slash := strings.LastIndexByte(path, '/')
			parentPath, name := path[:slash], path[slash+1:]
			parent, ok := plans[parentPath]
			if !ok {
				return nil, invalidPath("missing upload parent")
			}
			if dir, ok = parent.Children[name]; !ok {
				dir, err = r.createDirectory(ctx, parent.ID, name, path)
				if refreshed, ok := r.children[parent.ID]; ok && err == nil {
					// Reconciliation may also have discovered other siblings.
					plans[parentPath], err = indexUploadDirectory(parent.ID, parentPath, refreshed)
					r.invalidate(parent.ID)
				}
			} else if dir.Type != "directory" {
				return nil, remoteConflict("mkdir", path)
			}
		}
		if err != nil {
			return nil, err
		}
		id := itemID(dir)
		if id == "" || seen[id] {
			return nil, remoteError("upload tree", "missing or repeated directory ID", nil)
		}
		seen[id] = true
		children, err := s.documents.ListFolder(ctx, id)
		if err != nil {
			return nil, err
		}
		plans[path], err = indexUploadDirectory(id, path, children)
		if err != nil {
			return nil, err
		}
	}
	return plans, nil
}

func indexUploadDirectory(id, path string, items []anyshare.Item) (UploadDirectory, error) {
	children := make(map[string]anyshare.Item, len(items))
	for _, child := range items {
		if _, exists := children[child.Name]; exists {
			return UploadDirectory{}, remoteConflict("upload tree", path+"/"+child.Name)
		}
		child.ID = itemID(child)
		children[child.Name] = visibleItem(child, path+"/"+child.Name)
	}
	return UploadDirectory{ID: id, Children: children}, nil
}

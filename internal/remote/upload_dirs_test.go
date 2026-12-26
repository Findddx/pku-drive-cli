package remote

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/Findddx/pku-drive-cli/internal/anyshare"
)

func TestPrepareUploadDirectoriesBindsListingsToCreatedParents(t *testing.T) {
	docs := newFakeDocuments([]anyshare.Item{library("lib", "Library", "user_doc_lib")}, map[string][]anyshare.Item{
		"lib":      {directory("existing", "dst")},
		"existing": {directory("old", "old")},
		"old":      {file("doc", "there.txt")},
	})
	paths := []string{"/Library/dst", "/Library/dst/new", "/Library/dst/old", "/Library/dst/new/deep"}
	plans, err := NewService(docs).PrepareUploadDirectories(context.Background(), paths)
	if err != nil {
		t.Fatal(err)
	}
	if docs.entryCalls() != 1 || !reflect.DeepEqual(docs.createdNames(), []string{"new", "deep"}) {
		t.Fatalf("entry=%d created=%v", docs.entryCalls(), docs.createdNames())
	}
	for _, id := range []string{"lib", "existing", "old", "existing/new", "existing/new/deep"} {
		if got := docs.listCount(id); got != 1 {
			t.Fatalf("listed %q %d times", id, got)
		}
	}
	if plans[paths[3]].ID != "existing/new/deep" || plans[paths[2]].Children["there.txt"].Path != "/Library/dst/old/there.txt" {
		t.Fatalf("unexpected plans: %+v", plans)
	}
}

func TestPrepareUploadDirectoriesReconcilesWithoutReplaying(t *testing.T) {
	docs := newFakeDocuments([]anyshare.Item{library("lib", "Library", "user_doc_lib")}, nil)
	docs.createErr = errors.New("response lost")
	docs.afterCreate = func(d *fakeDocuments, parentID, name string) {
		d.addChild(parentID, directory("first", name))
		d.addChild(parentID, directory("other", "b"))
	}
	paths := []string{"/Library", "/Library/a", "/Library/b"}
	plans, err := NewService(docs).PrepareUploadDirectories(context.Background(), paths)
	if err != nil || plans[paths[2]].ID != "other" || docs.listCount("lib") != 2 || docs.createCount() != 1 {
		t.Fatalf("err=%v plans=%+v calls=%d creates=%v", err, plans, docs.listCount("lib"), docs.createdNames())
	}
}

func TestPrepareUploadDirectoriesRejectsAmbiguousNamesAndConflicts(t *testing.T) {
	for _, children := range [][]anyshare.Item{
		{file("one", "x"), file("two", "x")},
		{file("one", "x")},
		{directory("lib", "x")},
	} {
		docs := newFakeDocuments([]anyshare.Item{library("lib", "Library", "user_doc_lib")}, map[string][]anyshare.Item{"lib": children})
		_, err := NewService(docs).PrepareUploadDirectories(context.Background(), []string{"/Library", "/Library/x"})
		assertRemoteError(t, err)
		if docs.createCount() != 0 {
			t.Fatal("attempted to create a conflicting directory")
		}
	}
}

package files_test

import (
	"context"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
)

type stubPhysicalInspectorStore struct{}

func (stubPhysicalInspectorStore) Format() object.Format { return object.SHA1 }
func (stubPhysicalInspectorStore) Lookup(_ context.Context, name reference.Name) (reference.Value, error) {
	return reference.Value{}, &reference.NotExistError{Name: name}
}
func (stubPhysicalInspectorStore) Each(context.Context, string, func(reference.Ref) error) error {
	return nil
}
func (stubPhysicalInspectorStore) Update(context.Context, reference.Batch) (reference.BatchResult, error) {
	return reference.BatchResult{}, nil
}
func (stubPhysicalInspectorStore) WalkPhysical(_ context.Context, visit *files.PhysicalVisitor) error {
	if visit == nil {
		return nil
	}
	if visit.OnStart != nil {
		visit.OnStart(object.SHA1, nil)
	}
	if visit.OnExamined != nil {
		visit.OnExamined("HEAD")
	}
	if visit.OnUnexamined != nil {
		visit.OnUnexamined("config")
	}
	if visit.OnRootRegular != nil {
		visit.OnRootRegular("HEAD", []byte("ref: refs/heads/main\n"))
	}
	if visit.OnLooseEntry != nil {
		visit.OnLooseEntry(files.LoosePhysicalEntry{
			RelPath:    "refs/heads/main",
			Kind:       files.PhysicalEntryRegular,
			ModeString: "-rw-r--r--",
			Data:       []byte("1111111111111111111111111111111111111111\n"),
		})
	}
	if visit.OnPackedRefs != nil {
		visit.OnPackedRefs(files.PackedPhysicalFile{
			Regular:    true,
			ModeString: "-rw-r--r--",
			Data:       []byte("# pack-refs with: sorted \n"),
		})
	}
	return nil
}

func TestPhysicalInspectorContractAndDecoratorUnwrap(t *testing.T) {
	t.Parallel()

	if files.PhysicalEntryRegular.String() != "regular" ||
		files.PhysicalEntrySymlink.String() != "symlink" ||
		files.PhysicalEntryOther.String() != "other" ||
		files.PhysicalEntryKind(99).String() != "PhysicalEntryKind(99)" {
		t.Fatalf("unexpected PhysicalEntryKind.String values")
	}

	wrapped := reference.WrapValidator(stubPhysicalInspectorStore{}, reference.ValidatorFunc(func(context.Context, reference.ValidationRequest) error {
		return nil
	}))
	insp, ok := reference.UnwrapAs[files.PhysicalInspector](wrapped)
	if !ok {
		t.Fatal("UnwrapAs[files.PhysicalInspector](WrapValidator(stub)) = false")
	}

	var sawStart, sawExamined, sawUnexamined, sawRoot, sawLoose, sawPacked bool
	if err := insp.WalkPhysical(context.Background(), &files.PhysicalVisitor{
		OnStart:       func(f object.Format, _ func(string, bool) bool) { sawStart = f == object.SHA1 },
		OnExamined:    func(p string) { sawExamined = p == "HEAD" },
		OnUnexamined:  func(p string) { sawUnexamined = p == "config" },
		OnRootRegular: func(p string, _ []byte) { sawRoot = p == "HEAD" },
		OnLooseEntry:  func(e files.LoosePhysicalEntry) { sawLoose = e.Kind == files.PhysicalEntryRegular },
		OnPackedRefs:  func(pf files.PackedPhysicalFile) { sawPacked = pf.Regular },
	}); err != nil {
		t.Fatalf("WalkPhysical: %v", err)
	}
	if !sawStart || !sawExamined || !sawUnexamined || !sawRoot || !sawLoose || !sawPacked {
		t.Fatalf("callbacks missed: start=%v examined=%v unexamined=%v root=%v loose=%v packed=%v",
			sawStart, sawExamined, sawUnexamined, sawRoot, sawLoose, sawPacked)
	}
}

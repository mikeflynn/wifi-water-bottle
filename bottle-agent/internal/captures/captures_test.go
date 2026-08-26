package captures

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func storeWith(t *testing.T, names ...string) Store {
	t.Helper()
	dir := t.TempDir()
	for i, name := range names {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("row,"+name), 0o644); err != nil {
			t.Fatal(err)
		}
		// Distinct mtimes, oldest first, so ordering is assertable.
		stamp := time.Now().Add(time.Duration(i-len(names)) * time.Hour)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	return Store{Dir: dir}
}

func TestListReturnsOnlyWigleCSVFiles(t *testing.T) {
	store := storeWith(t, "Kismet-1.wiglecsv", "Kismet-1.kismet", "notes.txt")

	files, err := store.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(files) != 1 || files[0].Name != "Kismet-1.wiglecsv" {
		t.Fatalf("List() = %#v, want only the wiglecsv file", files)
	}
	if files[0].SizeBytes == 0 || files[0].ModifiedAt.IsZero() {
		t.Errorf("List() lost file metadata: %#v", files[0])
	}
}

func TestListReturnsNewestFirst(t *testing.T) {
	store := storeWith(t, "Kismet-old.wiglecsv", "Kismet-mid.wiglecsv", "Kismet-new.wiglecsv")

	files, err := store.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	want := []string{"Kismet-new.wiglecsv", "Kismet-mid.wiglecsv", "Kismet-old.wiglecsv"}
	for i, name := range want {
		if files[i].Name != name {
			t.Fatalf("List() = %#v, want %v", files, want)
		}
	}
}

func TestListIsEmptyWhenTheLogDirectoryIsMissing(t *testing.T) {
	// A Pi that has never surveyed is not an error condition.
	store := Store{Dir: filepath.Join(t.TempDir(), "absent")}

	files, err := store.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(files) != 0 {
		t.Errorf("List() = %#v, want empty", files)
	}
}

func TestOpenReadsAListedFile(t *testing.T) {
	store := storeWith(t, "Kismet-1.wiglecsv")

	reader, file, err := store.Open("Kismet-1.wiglecsv")
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer reader.Close()

	content, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "row,Kismet-1.wiglecsv" {
		t.Errorf("content = %q", content)
	}
	if file.SizeBytes != int64(len(content)) {
		t.Errorf("SizeBytes = %d, want %d", file.SizeBytes, len(content))
	}
}

func TestOpenRejectsPathTraversal(t *testing.T) {
	store := storeWith(t, "Kismet-1.wiglecsv")

	for _, name := range []string{
		"../../etc/shadow",
		"sub/Kismet-1.wiglecsv",
		"/etc/passwd",
		"..",
		"",
		"bad\x00.wiglecsv",
	} {
		if _, _, err := store.Open(name); !errors.Is(err, ErrUnsafeName) {
			t.Errorf("Open(%q) error = %v, want ErrUnsafeName", name, err)
		}
	}
}

func TestOpenRejectsAWellFormedNameThatIsNotListed(t *testing.T) {
	// Belt and braces: even a name with no separators must be one this store
	// is actually offering, so the client can never probe the directory.
	store := storeWith(t, "Kismet-1.wiglecsv")

	if _, _, err := store.Open("secrets.wiglecsv"); !errors.Is(err, ErrNotListed) {
		t.Errorf("Open() error = %v, want ErrNotListed", err)
	}
}

func TestOpenRejectsASymlinkEscapingTheDirectory(t *testing.T) {
	store := storeWith(t, "Kismet-1.wiglecsv")
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(store.Dir, "escape.wiglecsv")); err != nil {
		t.Fatal(err)
	}

	if _, _, err := store.Open("escape.wiglecsv"); err == nil {
		t.Error("Open() error = nil, want a symlink escaping the log directory to be rejected")
	}
}

func TestOpenRejectsASymlinkToASiblingInTheSameDirectory(t *testing.T) {
	// A symlink whose target resolves inside Dir would pass the parent-directory
	// check, so O_NOFOLLOW has to be the thing that refuses it — pin that here
	// rather than relying on the escaping-symlink case alone.
	store := storeWith(t, "Kismet-1.wiglecsv")
	if err := os.Symlink(
		filepath.Join(store.Dir, "Kismet-1.wiglecsv"),
		filepath.Join(store.Dir, "alias.wiglecsv"),
	); err != nil {
		t.Fatal(err)
	}

	if _, _, err := store.Open("alias.wiglecsv"); err == nil {
		t.Error("Open() error = nil, want a symlink to a sibling file to be rejected")
	}
}

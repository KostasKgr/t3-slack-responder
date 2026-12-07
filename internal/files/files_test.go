package files

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"app/internal/core"
	"app/internal/store"
)

func openTest(t *testing.T) (*Folders, *store.Store, string) {
	t.Helper()

	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	root := filepath.Join(dir, "shared", "files")
	f, err := Open(root, db, time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	// Let t.TempDir clean up.
	t.Cleanup(func() { os.Chmod(root, 0o755) })

	return f, db, root
}

func conversation(t *testing.T, db *store.Store, root string) int64 {
	t.Helper()

	c, err := db.CreateConversation(context.Background(), core.ConversationKey{Team: "T", Channel: "C", RootTS: root}, "c")
	if err != nil {
		t.Fatal(err)
	}

	return c.ID
}

func TestFoldersAreUnlistable(t *testing.T) {
	f, db, root := openTest(t)
	ctx := context.Background()

	info, err := os.Stat(root)
	if err != nil || info.Mode().Perm() != rootMode {
		t.Fatalf("root = %v, %v, want mode %o", info.Mode(), err, rootMode)
	}

	a, err := f.Conversation(ctx, conversation(t, db, "1.0"))
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := f.Conversation(ctx, conversation(t, db, "1.0")); again != a {
		t.Fatalf("folder changed: %q, %q", a, again)
	}

	path, err := Save(a, core.File{ID: "F1", Name: "deploy.log"}, func(w io.Writer) error {
		_, err := io.WriteString(w, "exit 137\n")
		return err
	})
	if err != nil || path != filepath.Join(a, "F1-deploy.log") {
		t.Fatalf("save = %q, %v", path, err)
	}

	// A path that was given opens; the root can't be listed.
	if data, err := os.ReadFile(path); err != nil || string(data) != "exit 137\n" {
		t.Fatalf("read = %q, %v", data, err)
	}
	if _, err := os.ReadDir(root); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("listing the root = %v, want permission denied", err)
	}

	// Opening again keeps the root unlistable.
	if _, err := Open(root, db, time.Hour, f.log); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(root); info.Mode().Perm() != rootMode {
		t.Fatalf("root mode after reopening = %o", info.Mode().Perm())
	}
}

func TestSaveLeavesNothingBehindOnFailure(t *testing.T) {
	f, db, _ := openTest(t)

	folder, err := f.Conversation(context.Background(), conversation(t, db, "1.0"))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := Save(folder, core.File{ID: "F1", Name: "a.txt"}, func(w io.Writer) error {
		io.WriteString(w, "half")
		return errors.New("connection reset")
	}); err == nil {
		t.Fatal("expected the failed download to fail the save")
	}

	big := make([]byte, MaxBytes+1)
	if _, err := Save(folder, core.File{ID: "F2", Name: "big.bin"}, func(w io.Writer) error {
		_, err := w.Write(big)
		return err
	}); !errors.Is(err, errTooLarge) {
		t.Fatalf("save of a large file = %v, want it refused", err)
	}

	if entries, err := os.ReadDir(folder); err != nil || len(entries) != 0 {
		t.Fatalf("folder holds %v, %v, want nothing", entries, err)
	}
}

func TestCleanupDeletesIdleConversations(t *testing.T) {
	f, db, _ := openTest(t)
	ctx := context.Background()

	idleID, activeID := conversation(t, db, "1.0"), conversation(t, db, "2.0")
	idle, _ := f.Conversation(ctx, idleID)
	active, _ := f.Conversation(ctx, activeID)
	for _, folder := range []string{idle, active} {
		if _, err := Save(folder, core.File{ID: "F1", Name: "a.txt"}, func(w io.Writer) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}

	time.Sleep(5 * time.Millisecond)
	cutoff := time.Now()
	if err := db.TouchConversation(ctx, activeID); err != nil {
		t.Fatal(err)
	}

	if err := f.Cleanup(ctx, cutoff); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(idle); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("idle folder = %v, want it deleted", err)
	}
	if _, err := os.Stat(filepath.Join(active, "F1-a.txt")); err != nil {
		t.Fatalf("active folder's file: %v", err)
	}

	// A later message in the idle conversation gets a new folder.
	again, err := f.Conversation(ctx, idleID)
	if err != nil || again == idle {
		t.Fatalf("folder after cleanup = %q, %v, want a new one", again, err)
	}
}

func TestFileName(t *testing.T) {
	for _, tt := range []struct {
		file core.File
		want string
	}{
		{core.File{ID: "F1", Name: "deploy.log"}, "F1-deploy.log"},
		{core.File{ID: "F2", Name: "../../etc/passwd"}, "F2-_.._etc_passwd"},
		{core.File{ID: "F3", Name: ".env"}, "F3-env"},
		{core.File{ID: "F4", Name: "a\x00b\nc"}, "F4-a_b_c"},
		{core.File{ID: "F6", Name: "deploy log (1) [prod]`#?%&.txt"}, "F6-deploy_log__1___prod______.txt"},
		{core.File{ID: "F7", Name: "Στιγμιότυπο 1.png"}, "F7-Στιγμιότυπο_1.png"},
		{core.File{Name: ""}, "file-file"},
		{core.File{ID: "F5", Name: strings.Repeat("é", 100)}, "F5-" + strings.Repeat("é", 60)},
	} {
		if got := FileName(tt.file); got != tt.want {
			t.Errorf("FileName(%q) = %q, want %q", tt.file.Name, got, tt.want)
		}
	}
}

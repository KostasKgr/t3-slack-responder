// Package files keeps the files shared in Slack conversations on disk, a
// folder per conversation, where the agent's sandbox reads them at the same
// path. docs/adr/0001-shared-files-in-the-agent-sandbox.md has the design.
package files

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"app/internal/core"
	"app/internal/store"
)

// MaxBytes is the largest file saved.
const MaxBytes = 50 << 20

// rootMode lets anyone open a path they were given under the root, but
// nobody list the conversations' folders. The sandbox mounts the root
// read-only, so the agent can't change it.
const rootMode = 0o311

// Folders saves shared files under a root folder, in a folder per
// conversation with a random name. The root can't be listed, so the store
// keeps track of the conversations' folders.
type Folders struct {
	root string
	db   *store.Store
	keep time.Duration
	log  *slog.Logger
}

// Open prepares the root folder. Files of a conversation are deleted keep
// after its last activity.
func Open(root string, db *store.Store, keep time.Duration, logger *slog.Logger) (*Folders, error) {
	if err := os.MkdirAll(filepath.Dir(root), 0o755); err != nil {
		return nil, err
	}
	if err := os.Mkdir(root, rootMode); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	if err := os.Chmod(root, rootMode); err != nil {
		return nil, err
	}

	return &Folders{root: root, db: db, keep: keep, log: logger.With("component", "files")}, nil
}

// Conversation returns the conversation's folder, creating it.
func (f *Folders) Conversation(ctx context.Context, convID int64) (string, error) {
	name, err := f.db.FilesFolder(ctx, convID)
	if err != nil {
		return "", err
	}

	path := filepath.Join(f.root, name)
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}

	return path, nil
}

var errTooLarge = fmt.Errorf("the file is larger than %d MB", MaxBytes>>20)

// Save writes a file into a conversation folder through fill and returns its
// path. The file appears only once complete, and a second save replaces it.
func Save(folder string, file core.File, fill func(io.Writer) error) (string, error) {
	tmp, err := os.CreateTemp(folder, ".partial-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())

	if err := fill(&limitWriter{w: tmp, left: MaxBytes}); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}

	path := filepath.Join(folder, FileName(file))
	if err := os.Rename(tmp.Name(), path); err != nil {
		return "", err
	}

	return path, nil
}

// FileName is the saved name: the Slack file ID and the file's name, made
// safe for a path and for a Markdown link to it. The ID keeps two files with
// the same name apart.
func FileName(file core.File) string {
	return safeName(file.ID, "file") + "-" + safeName(file.Name, "file")
}

// safeName keeps a name to letters, digits, '.', '_', '-' and '+', with any
// other character replaced by '_', and to one path element of at most 120
// bytes without a leading dot.
func safeName(name, fallback string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("._-+", r) {
			return r
		}
		return '_'
	}, name)
	name = strings.TrimLeft(name, ".")

	for len(name) > 120 {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	if name == "" {
		return fallback
	}

	return name
}

// Run deletes the folders of idle conversations, at start and then
// regularly, until the context ends.
func (f *Folders) Run(ctx context.Context) error {
	ticker := time.NewTicker(min(time.Hour, max(f.keep/4, time.Second)))
	defer ticker.Stop()

	for {
		if err := f.Cleanup(ctx, time.Now().Add(-f.keep)); err != nil && ctx.Err() == nil {
			f.log.Warn("Failed to delete old shared files", "error", err)
		}

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Cleanup deletes the folders of conversations with no activity since
// before.
func (f *Folders) Cleanup(ctx context.Context, before time.Time) error {
	idle, err := f.db.IdleFilesFolders(ctx, before)
	if err != nil {
		return err
	}

	for _, ref := range idle {
		if err := removeFolder(filepath.Join(f.root, ref.Name)); err != nil {
			return fmt.Errorf("delete files folder of conversation %d: %w", ref.ConversationID, err)
		}
		if err := f.db.ForgetFilesFolder(ctx, ref); err != nil {
			return err
		}
		f.log.Info("Deleted the shared files of an idle conversation", "conversation_id", ref.ConversationID)
	}

	return nil
}

// removeFolder deletes a conversation folder and its files. os.RemoveAll
// can't, because it opens the root, which can't be listed.
func removeFolder(path string) error {
	entries, err := os.ReadDir(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}

	for _, e := range entries {
		if err := os.Remove(filepath.Join(path, e.Name())); err != nil {
			return err
		}
	}

	return os.Remove(path)
}

type limitWriter struct {
	w    io.Writer
	left int
}

func (l *limitWriter) Write(p []byte) (int, error) {
	if len(p) > l.left {
		return 0, errTooLarge
	}
	l.left -= len(p)

	return l.w.Write(p)
}

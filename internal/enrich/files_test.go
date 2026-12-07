package enrich

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"app/internal/core"
	"app/internal/files"
	"app/internal/store"
)

// fileSlack serves file contents by URL; every other Slack call is unused.
type fileSlack struct {
	core.SlackAPI
	files     map[string][]byte
	downloads int
}

func (s *fileSlack) DownloadFile(_ context.Context, f core.File, w io.Writer) error {
	s.downloads++
	data, ok := s.files[f.URL]
	if !ok {
		return errors.New("not found")
	}
	_, err := w.Write(data)

	return err
}

// png is the start of a PNG file.
var png = append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 32)...)

func newFiles(t *testing.T, contents map[string][]byte, textBytes int) (*Files, *fileSlack) {
	t.Helper()

	slack := &fileSlack{files: contents}

	return &Files{Slack: slack, TextBytes: textBytes, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}, slack
}

// withFolders saves files under a temporary root and returns a conversation
// to save them for.
func withFolders(t *testing.T, f *Files) core.Conversation {
	t.Helper()

	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	root := filepath.Join(dir, "files")
	if f.Folders, err = files.Open(root, db, time.Hour, f.Log); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(root, 0o755) })

	conv, err := db.CreateConversation(context.Background(), core.ConversationKey{Team: "T", Channel: "C", RootTS: "1.0"}, "c")
	if err != nil {
		t.Fatal(err)
	}

	return conv
}

func TestFilesSavesEveryFileAndPreviewsText(t *testing.T) {
	f, _ := newFiles(t, map[string][]byte{
		"u/shot.png":    png,
		"u/notes.txt":   []byte("hello\nworld\n"),
		"u/old.log":     []byte("earlier log\n"),
		"u/archive.zip": []byte("PK\x03\x04"),
	}, 1000)
	conv := withFolders(t, f)

	env := &core.Envelope{
		History: []core.HistoryMessage{{Files: []core.File{{ID: "F4", Name: "old.log", Mimetype: "text/plain", URL: "u/old.log"}}}},
		Files: []core.File{
			{ID: "F1", Name: "shot.png", Mimetype: "image/png", Size: len(png), URL: "u/shot.png"},
			{ID: "F2", Name: "notes.txt", Mimetype: "text/plain", URL: "u/notes.txt"},
			{ID: "F3", Name: "archive.zip", Mimetype: "application/zip", URL: "u/archive.zip"},
			{ID: "F5", Name: "missing.txt", Mimetype: "text/plain", URL: "u/missing"},
			{ID: "F6", Name: "drive.txt", Mimetype: "text/plain"},
		},
	}
	if err := f.OnThreadCreate(context.Background(), conv, core.InboundMessage{}, env); err != nil {
		t.Fatal(err)
	}
	if err := f.OnMessage(context.Background(), conv, core.InboundMessage{}, env); err != nil {
		t.Fatal(err)
	}

	folder := filepath.Dir(env.Files[0].Content.Path)
	check := func(file core.File, data []byte, preview string) {
		t.Helper()
		if file.Content == nil || file.Content.Path != filepath.Join(folder, file.ID+"-"+file.Name) || file.Content.Text != preview {
			t.Fatalf("%s content = %+v", file.Name, file.Content)
		}
		if got, err := os.ReadFile(file.Content.Path); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("%s saved = %q, %v", file.Name, got, err)
		}
	}
	check(env.Files[0], png, "")
	check(env.Files[1], []byte("hello\nworld\n"), "hello\nworld")
	check(env.Files[2], []byte("PK\x03\x04"), "")
	check(env.History[0].Files[0], []byte("earlier log\n"), "earlier log")

	if env.Files[3].Content != nil || env.Files[4].Content != nil {
		t.Fatalf("unreadable files = %+v, %+v, want descriptions only", env.Files[3].Content, env.Files[4].Content)
	}
	if entries, _ := os.ReadDir(folder); len(entries) != 4 {
		t.Fatalf("folder holds %d entries, want the 4 saved files", len(entries))
	}
}

func TestFilesWithoutFoldersPreviewTextOnly(t *testing.T) {
	f, slack := newFiles(t, map[string][]byte{"u/shot.png": png, "u/notes.txt": []byte("hello")}, 1000)

	env := &core.Envelope{Files: []core.File{
		{Name: "shot.png", Mimetype: "image/png", URL: "u/shot.png"},
		{Name: "notes.txt", Mimetype: "text/plain", URL: "u/notes.txt"},
	}}
	f.OnMessage(context.Background(), core.Conversation{}, core.InboundMessage{}, env)

	if env.Files[0].Content != nil || slack.downloads != 1 {
		t.Fatalf("image = %+v after %d downloads, want it described only", env.Files[0].Content, slack.downloads)
	}
	if c := env.Files[1].Content; c == nil || c.Text != "hello" || c.Path != "" {
		t.Fatalf("text file = %+v, want a preview without a path", c)
	}
}

func TestFilesShareTheTextBudget(t *testing.T) {
	small := "short file"
	var long strings.Builder
	for i := range 200 {
		fmt.Fprintf(&long, "line %03d\n", i)
	}

	f, _ := newFiles(t, map[string][]byte{"u/small": []byte(small), "u/a": []byte(long.String()), "u/b": []byte(long.String())}, 410)
	env := &core.Envelope{Files: []core.File{
		{Name: "a.log", Size: long.Len(), URL: "u/a"},
		{Name: "small.txt", Size: len(small), URL: "u/small"},
		{Name: "b.log", Size: long.Len(), URL: "u/b"},
	}}
	f.OnMessage(context.Background(), core.Conversation{}, core.InboundMessage{}, env)

	if c := env.Files[1].Content; c == nil || c.Text != small || c.Omitted != 0 {
		t.Fatalf("small file = %+v, want it whole", c)
	}

	// The small file leaves 400 bytes: 200 each, 50 from the start and 150
	// from the end, cut at line breaks.
	for _, i := range []int{0, 2} {
		c := env.Files[i].Content
		if c == nil || c.Text != "line 000\nline 001\nline 002\nline 003\nline 004" ||
			!strings.HasSuffix(c.Tail, "line 198\nline 199") || strings.Contains(c.Tail, "\n\n") {
			t.Fatalf("%s = %+v", env.Files[i].Name, c)
		}
		// Only the final line break is dropped.
		if got := len(c.Text) + len(c.Tail) + c.Omitted; got != long.Len()-1 {
			t.Errorf("%s keeps %d + %d bytes and omits %d, want %d in all", env.Files[i].Name, len(c.Text), len(c.Tail), c.Omitted, long.Len()-1)
		}
		if len(c.Text)+len(c.Tail) > 200 {
			t.Errorf("%s uses %d bytes, over its 200", env.Files[i].Name, len(c.Text)+len(c.Tail))
		}
	}
}

func TestHeadTail(t *testing.T) {
	tests := []struct {
		name       string
		head, tail int
		writes     []string
		want       *core.FileContent
		ok         bool
	}{
		{"whole", 4, 8, []string{"abc", "def\n"}, &core.FileContent{Text: "abcdef"}, true},
		{"empty", 4, 8, nil, nil, true},
		{"cut without line breaks", 4, 4, []string{"abcdefghijkl"}, &core.FileContent{Text: "abcd", Tail: "ijkl", Omitted: 4}, true},
		{"cut at line breaks", 6, 6, []string{"abcd\nefgh", "ij\nklmno"}, &core.FileContent{Text: "abcd", Tail: "klmno", Omitted: 8}, true},
		{"keep most of a long line", 6, 6, []string{"ab\ncdefgh", "ijk\nlm"}, &core.FileContent{Text: "ab\ncde", Tail: "ijk\nlm", Omitted: 3}, true},
		{"split runes", 4, 4, []string{"abcé", "xxxxxé€"}, &core.FileContent{Text: "abc", Tail: "€", Omitted: 9}, true},
		{"binary", 4, 4, []string{"ab\x00cd"}, nil, false},
		{"small writes keep the end", 2, 3, []string{"a", "b", "c", "d", "e", "f", "g", "h"}, &core.FileContent{Text: "ab", Tail: "fgh", Omitted: 3}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := &headTail{headMax: tt.head, tailMax: tt.tail}
			for _, w := range tt.writes {
				h.Write([]byte(w))
			}

			got, ok := h.content()
			if ok != tt.ok || fmt.Sprint(got) != fmt.Sprint(tt.want) {
				t.Fatalf("content() = %+v, %v; want %+v, %v", got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestIsText(t *testing.T) {
	for _, f := range []core.File{
		{Name: "a.log", Mimetype: "application/octet-stream"}, {Name: "x", Mimetype: "text/x-python"},
		{Name: "values", Mimetype: "application/x-yaml"}, {Name: "Dockerfile"}, {Name: "main.TF"},
	} {
		if !isText(f) {
			t.Errorf("%+v is not text", f)
		}
	}
	for _, f := range []core.File{{Name: "a.zip", Mimetype: "application/zip"}, {Name: "a.pdf", Mimetype: "application/pdf"}} {
		if isText(f) {
			t.Errorf("%+v is text", f)
		}
	}
}

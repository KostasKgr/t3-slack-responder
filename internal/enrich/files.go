package enrich

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"app/internal/core"
	"app/internal/files"
)

// textTypes are text formats Slack doesn't label text/*.
var textTypes = map[string]bool{
	"application/json": true, "application/x-ndjson": true, "application/ld+json": true,
	"application/xml": true, "application/yaml": true, "application/x-yaml": true, "application/toml": true,
	"application/javascript": true, "application/x-javascript": true, "application/typescript": true,
	"application/x-sh": true, "application/x-shellscript": true, "application/sql": true, "application/graphql": true,
}

// textExtensions catch text files that Slack labels by a generic type.
var textExtensions = map[string]bool{
	".txt": true, ".log": true, ".md": true, ".json": true, ".jsonl": true, ".yaml": true, ".yml": true,
	".toml": true, ".xml": true, ".csv": true, ".tsv": true, ".ini": true, ".conf": true, ".cfg": true,
	".properties": true, ".env": true, ".tf": true, ".tfvars": true, ".hcl": true, ".sh": true, ".bash": true,
	".zsh": true, ".ps1": true, ".py": true, ".go": true, ".js": true, ".mjs": true, ".cjs": true, ".ts": true,
	".tsx": true, ".jsx": true, ".java": true, ".kt": true, ".groovy": true, ".gradle": true, ".rb": true,
	".rs": true, ".php": true, ".cs": true, ".c": true, ".h": true, ".cpp": true, ".sql": true, ".graphql": true,
	".diff": true, ".patch": true, ".html": true, ".css": true, ".scss": true, ".j2": true, ".tpl": true,
}

// textNames are text files without an extension.
var textNames = map[string]bool{"dockerfile": true, "makefile": true, "jenkinsfile": true, "vagrantfile": true}

func isText(f core.File) bool {
	name := strings.ToLower(f.Name)

	return strings.HasPrefix(f.Mimetype, "text/") || textTypes[f.Mimetype] ||
		textExtensions[path.Ext(name)] || textNames[name]
}

// Files gives the agent the shared files of the message and of the earlier
// messages sent with it. Each file is saved in the conversation's folder,
// which the agent's sandbox mounts at the same path, and a text file is also
// previewed in the envelope within a byte budget per message. A file that
// can't be read stays a description, so one failure holds nothing back.
type Files struct {
	Slack core.SlackAPI
	// Folders saves the files; nil leaves the text previews only.
	Folders *files.Folders
	// TextBytes is the text preview budget per message.
	TextBytes int
	Log       *slog.Logger
}

// OnThreadCreate creates the conversation's folder before its first send,
// which is when a sandbox per thread would mount it.
func (f *Files) OnThreadCreate(ctx context.Context, conv core.Conversation, _ core.InboundMessage, _ *core.Envelope) error {
	if f.Folders == nil {
		return nil
	}

	_, err := f.Folders.Conversation(ctx, conv.ID)

	return err
}

func (f *Files) OnMessage(ctx context.Context, conv core.Conversation, _ core.InboundMessage, env *core.Envelope) error {
	var texts, others []*core.File
	add := func(file *core.File) {
		switch {
		case file.URL == "":
		case isText(*file):
			texts = append(texts, file)
		default:
			others = append(others, file)
		}
	}
	for i := range env.Files {
		add(&env.Files[i])
	}
	for i := len(env.History) - 1; i >= 0; i-- {
		for j := range env.History[i].Files {
			add(&env.History[i].Files[j])
		}
	}
	if len(texts)+len(others) == 0 {
		return nil
	}

	folder := ""
	if f.Folders != nil {
		var err error
		if folder, err = f.Folders.Conversation(ctx, conv.ID); err != nil {
			f.Log.Warn("Failed to prepare the conversation's files folder", "error", err)
		}
	}

	// Smaller text files go first and leave what they don't use of the
	// budget to the larger ones.
	slices.SortStableFunc(texts, func(a, b *core.File) int { return previewSize(a) - previewSize(b) })

	remaining := f.TextBytes
	for i, file := range texts {
		if content := f.fetch(ctx, file, folder, remaining/(len(texts)-i)); content != nil {
			file.Content = content
			remaining -= len(content.Text) + len(content.Tail)
		}
	}
	if folder != "" {
		for _, file := range others {
			file.Content = f.fetch(ctx, file, folder, 0)
		}
	}

	return nil
}

// previewSize orders files of unknown size last.
func previewSize(f *core.File) int {
	if f.Size <= 0 {
		return files.MaxBytes
	}

	return f.Size
}

// fetch downloads a file: into the folder when there is one, and into a
// preview of at most budget bytes, a quarter from its start and the rest
// from its end, where a log's errors are.
func (f *Files) fetch(ctx context.Context, file *core.File, folder string, budget int) *core.FileContent {
	log := f.Log.With("file", file.Name, "file_id", file.ID)

	if folder == "" && budget == 0 {
		return nil
	}
	if file.Size > files.MaxBytes {
		log.Info("Not reading a shared file over the size limit", "size", file.Size)
		return nil
	}

	var preview *headTail
	if budget > 0 {
		preview = &headTail{headMax: budget / 4, tailMax: budget - budget/4}
	}
	download := func(w io.Writer) error {
		if preview != nil {
			w = io.MultiWriter(w, preview)
		}
		return f.Slack.DownloadFile(ctx, *file, w)
	}

	content := &core.FileContent{}
	if folder != "" {
		path, err := files.Save(folder, *file, download)
		if err != nil {
			log.Warn("Failed to save a shared file", "error", err)
			return nil
		}
		content.Path = path
	} else if err := download(io.Discard); err != nil {
		log.Warn("Failed to download a shared file", "error", err)
		return nil
	}

	if preview != nil {
		text, ok := preview.content()
		if !ok {
			log.Info("A shared text file holds binary data")
		} else if text != nil {
			content.Text, content.Tail, content.Omitted = text.Text, text.Tail, text.Omitted
		}
	}

	if content.Path == "" && content.Text == "" {
		return nil
	}

	return content
}

// headTail keeps the first headMax and the last tailMax bytes written.
type headTail struct {
	headMax, tailMax int
	head, tail       []byte
	total            int
}

func (h *headTail) Write(p []byte) (int, error) {
	h.total += len(p)

	rest := p
	if n := min(h.headMax-len(h.head), len(rest)); n > 0 {
		h.head = append(h.head, rest[:n]...)
		rest = rest[n:]
	}

	h.tail = append(h.tail, rest...)
	if len(h.tail) > 2*h.tailMax {
		h.tail = append([]byte(nil), h.tail[len(h.tail)-h.tailMax:]...)
	}

	return len(p), nil
}

// content returns the kept text. A cut file is cut at line breaks where
// possible. It reports false for binary data.
func (h *headTail) content() (*core.FileContent, bool) {
	head, tail := h.head, h.tail
	if len(tail) > h.tailMax {
		tail = tail[len(tail)-h.tailMax:]
	}

	if bytes.IndexByte(head, 0) >= 0 || bytes.IndexByte(tail, 0) >= 0 {
		return nil, false
	}

	if h.total <= len(head)+len(tail) {
		text := strings.TrimRight(toText(append(slices.Clip(head), tail...)), "\r\n")
		if text == "" {
			return nil, true
		}
		return &core.FileContent{Text: text}, true
	}

	if i := bytes.LastIndexByte(head, '\n'); i > len(head)/2 {
		head = head[:i]
	}
	if i := bytes.IndexByte(tail, '\n'); i >= 0 && i < len(tail)/2 {
		tail = tail[i+1:]
	}
	head = trimPartialRuneEnd(head)
	tail = trimPartialRuneStart(tail)

	return &core.FileContent{
		Text:    strings.TrimRight(toText(head), "\r\n"),
		Tail:    strings.TrimRight(toText(tail), "\r\n"),
		Omitted: h.total - len(head) - len(tail),
	}, true
}

func toText(b []byte) string {
	return strings.ToValidUTF8(string(b), "�")
}

// trimPartialRuneEnd drops a UTF-8 sequence cut at the end.
func trimPartialRuneEnd(b []byte) []byte {
	for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				return b[:i]
			}
			break
		}
	}

	return b
}

// trimPartialRuneStart drops the continuation bytes of a sequence cut at the
// start.
func trimPartialRuneStart(b []byte) []byte {
	for i := 0; i < len(b) && i < utf8.UTFMax; i++ {
		if utf8.RuneStart(b[i]) {
			return b[i:]
		}
	}

	return b
}

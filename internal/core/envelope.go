package core

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Envelope is the structured form of a message forwarded to T3. Enrichers fill
// it in and Format renders it.
//
// The rendered format is a contract with examples/pi/project-prompt.md.
// A <slack> envelope holds what people wrote in the shared Slack thread.
// The lines before it are the responder's notes on participants and files,
// and other messages can be private maintainer input.
// docs/adr/0002-slack-envelope-visible-in-t3.md explains the layout.
type Envelope struct {
	AuthorID     string
	Author       string
	Channel      string
	TS           string
	Mentioned    bool
	Participants []Participant
	History      []HistoryMessage
	Text         string
	Files        []File
}

// ParticipantIDs returns the IDs of the participants introduced in this
// envelope.
func (e *Envelope) ParticipantIDs() []string {
	ids := make([]string, 0, len(e.Participants))
	for _, p := range e.Participants {
		ids = append(ids, p.ID)
	}

	return ids
}

// Format renders the envelope as the text sent to T3: Markdown whose tag lines
// are inline code, so the T3 apps show them, the mobile app included. The
// participant and file lines come first, then the <slack> envelope with what
// people wrote. Blank lines separate the notes, the earlier messages and the
// new message. Nothing is indented: message text keeps its exact whitespace.
func (e *Envelope) Format() string {
	var b strings.Builder

	var notes []string
	for _, p := range e.Participants {
		notes = append(notes, participantLine(p))
	}
	for _, h := range e.History {
		notes = append(notes, fileLines(h.TS, h.Files)...)
	}
	notes = append(notes, fileLines(e.TS, e.Files)...)
	if len(notes) > 0 {
		b.WriteString(strings.Join(notes, "\n"))
		b.WriteString("\n\n")
	}

	var tag strings.Builder
	tag.WriteString("<slack")
	writeAttr(&tag, "author", e.Author)
	writeAttr(&tag, "author_id", e.AuthorID)
	writeAttr(&tag, "channel", e.Channel)
	writeAttr(&tag, "ts", e.TS)
	writeAttr(&tag, "mentions_you", strconv.FormatBool(e.Mentioned))
	tag.WriteString(">")
	b.WriteString(code(tag.String()))

	var blocks []string

	if len(e.History) > 0 {
		messages := make([]string, 0, len(e.History))
		for _, h := range e.History {
			var mb strings.Builder
			mb.WriteString("<message")
			writeAttr(&mb, "author", h.Author)
			writeAttr(&mb, "author_id", h.AuthorID)
			if h.BotID != "" {
				writeAttr(&mb, "bot", "true")
			}
			writeAttr(&mb, "ts", h.TS)
			mb.WriteString(">")

			lines := []string{code(mb.String())}
			if body := messageBody(h.Text, h.Files); body != "" {
				lines = append(lines, body)
			}
			lines = append(lines, code("</message>"))
			messages = append(messages, strings.Join(lines, "\n"))
		}
		blocks = append(blocks, code("<earlier_messages>")+"\n"+strings.Join(messages, "\n\n")+"\n"+code("</earlier_messages>"))
	}

	if body := messageBody(e.Text, e.Files); body != "" {
		blocks = append(blocks, body)
	}

	// A lone message sits right under the tag; several blocks get a blank line
	// before each.
	sep := "\n"
	if len(blocks) > 1 {
		sep = "\n\n"
	}
	for _, block := range blocks {
		b.WriteString(sep)
		b.WriteString(block)
	}
	b.WriteString("\n")
	b.WriteString(code("</slack>"))

	return b.String()
}

func participantLine(p Participant) string {
	var b strings.Builder
	b.WriteString("<participant")
	writeAttr(&b, "id", p.ID)
	writeAttr(&b, "name", p.Name)
	writeAttr(&b, "full_name", p.FullName)
	writeAttr(&b, "email", p.Email)
	writeAttr(&b, "title", p.Title)
	writeAttr(&b, "tz", p.TZ)
	for _, name := range slices.Sorted(maps.Keys(p.Fields)) {
		writeAttr(&b, name, p.Fields[name])
	}
	b.WriteString("/>")

	return code(b.String())
}

// fileLines describes the files a message shared. A saved image is embedded on
// the next line and any other saved file is linked, so the T3 apps show and
// open them; the model reads the path from the link.
func fileLines(ts string, files []File) []string {
	lines := make([]string, 0, len(files))
	for _, f := range files {
		var b strings.Builder
		b.WriteString("<file")
		writeAttr(&b, "message_ts", ts)
		writeAttr(&b, "name", f.Name)
		writeAttr(&b, "type", f.Mimetype)
		if f.Size > 0 {
			writeAttr(&b, "size", strconv.Itoa(f.Size))
		}
		b.WriteString("/>")

		line := code(b.String())
		if c := f.Content; c != nil && c.Path != "" {
			link := "[" + linkLabel(f.Name) + "](" + linkDestination(c.Path) + ")"
			if strings.HasPrefix(f.Mimetype, "image/") {
				line += "\n!" + link
			} else {
				line += " " + link
			}
		}
		lines = append(lines, line)
	}

	return lines
}

// messageBody is the guarded text followed by a fenced preview of each text
// file the message shared.
func messageBody(text string, files []File) string {
	var parts []string
	if text != "" {
		parts = append(parts, guardBody(text))
	}

	for _, f := range files {
		c := f.Content
		if c == nil || c.Text == "" {
			continue
		}

		preview := guardBody(c.Text)
		if c.Omitted > 0 {
			preview += fmt.Sprintf("\n[… %d bytes left out …]\n", c.Omitted) + guardBody(c.Tail)
		}
		fence := codeFence(preview)

		var tag strings.Builder
		tag.WriteString("<file_preview")
		writeAttr(&tag, "name", f.Name)
		tag.WriteString(">")

		parts = append(parts, code(tag.String())+"\n"+fence+"text\n"+preview+"\n"+fence+"\n"+code("</file_preview>"))
	}

	return strings.Join(parts, "\n")
}

// code wraps a tag line in inline code. Tags never contain a backtick:
// attribute values escape it.
func code(tag string) string {
	return "`" + tag + "`"
}

var backtickRun = regexp.MustCompile("`+")

// codeFence is longer than any run of backticks in the content, so the
// content can't close the block.
func codeFence(content string) string {
	n := 3
	for _, run := range backtickRun.FindAllString(content, -1) {
		n = max(n, len(run)+1)
	}

	return strings.Repeat("`", n)
}

var linkLabelEscaper = strings.NewReplacer(`\`, `\\`, `[`, `\[`, `]`, `\]`, "\n", " ")

func linkLabel(name string) string {
	if name == "" {
		name = "file"
	}

	return linkLabelEscaper.Replace(name)
}

// linkDestination is the path as a Markdown link destination. Saved paths
// hold only safe characters; anything else is wrapped in angle brackets.
func linkDestination(path string) string {
	if strings.ContainsAny(path, " ()<>") {
		return "<" + path + ">"
	}

	return path
}

func writeAttr(b *strings.Builder, name, value string) {
	if value == "" {
		return
	}

	b.WriteString(" ")
	b.WriteString(name)
	b.WriteString(`="`)
	b.WriteString(attrEscaper.Replace(value))
	b.WriteString(`"`)
}

// A backtick in a value would end the tag line's inline code.
var attrEscaper = strings.NewReplacer(`&`, "&amp;", `"`, "&quot;", `<`, "&lt;", `>`, "&gt;", "`", "&#96;")

// Slack already escapes <, > and & in message text, but backfilled or edited
// text, and file content, must never be able to close the envelope and pose
// as maintainer input. </file also covers </file_preview.
var bodyGuard = regexp.MustCompile(`(?i)</(slack|message|earlier_messages|file)`)

func guardBody(text string) string {
	return bodyGuard.ReplaceAllString(text, "&lt;/$1")
}

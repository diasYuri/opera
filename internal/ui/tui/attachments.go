package tui

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"

	"charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/iterm2"
	"github.com/charmbracelet/x/ansi/kitty"
	"golang.org/x/term"
)

type AttachmentPreview struct {
	Path, Kind, MIMEType string
	Bytes, Width, Height int
	Data                 []byte
	Inline               string
}

type AttachmentPreviewProvider interface {
	AttachmentPreviews(context.Context) ([]AttachmentPreview, error)
}

// ClipboardImageProvider is implemented by the delivery adapter because
// clipboard access is an operating-system effect, not a presentation concern.
type ClipboardImageProvider interface {
	ReadClipboardImage(context.Context) ([]byte, error)
}

type ClipboardTextProvider interface {
	ReadClipboardText(context.Context) (string, error)
}

type attachmentPreviewsMsg struct {
	items []AttachmentPreview
	err   error
}

type imageProtocol string

const (
	imageProtocolNone  imageProtocol = ""
	imageProtocolKitty imageProtocol = "kitty"
	imageProtocolITerm imageProtocol = "iterm2"
)

func terminalImageProtocol(output io.Writer) imageProtocol {
	file, ok := output.(*os.File)
	if !ok || !term.IsTerminal(int(file.Fd())) {
		return imageProtocolNone
	}
	if term := strings.ToLower(os.Getenv("TERM")); term == "xterm-kitty" || os.Getenv("KITTY_WINDOW_ID") != "" || strings.EqualFold(os.Getenv("TERM_PROGRAM"), "ghostty") {
		return imageProtocolKitty
	}
	switch os.Getenv("TERM_PROGRAM") {
	case "iTerm.app", "WezTerm":
		return imageProtocolITerm
	default:
		return imageProtocolNone
	}
}

func (m model) loadAttachmentPreviews() tea.Cmd {
	provider, ok := m.service.(AttachmentPreviewProvider)
	if !ok {
		return nil
	}
	return func() tea.Msg {
		items, err := provider.AttachmentPreviews(m.ctx)
		return attachmentPreviewsMsg{items: items, err: err}
	}
}

func (m model) readClipboardPaste() tea.Cmd {
	imageProvider, canReadImage := m.service.(ClipboardImageProvider)
	textProvider, canReadText := m.service.(ClipboardTextProvider)
	if !canReadImage && !canReadText {
		return func() tea.Msg { return clipboardTextMsg{err: fmt.Errorf("clipboard is unavailable")} }
	}
	return func() tea.Msg {
		if canReadText {
			text, err := textProvider.ReadClipboardText(m.ctx)
			if err == nil && text != "" && len(text) <= 16<<20 {
				if cleaned := safeText(text); cleaned != "" {
					return clipboardTextMsg{text: cleaned}
				}
			}
		}
		if canReadImage {
			data, err := imageProvider.ReadClipboardImage(m.ctx)
			if err == nil && len(data) > 0 && len(data) <= 16<<20 {
				if _, err := png.DecodeConfig(bytes.NewReader(data)); err == nil {
					return clipboardImageMsg{data: data}
				}
			}
		}
		return clipboardTextMsg{err: fmt.Errorf("clipboard has no supported text or image")}
	}
}

func savePastedImage(root string, data []byte) tea.Cmd {
	return func() tea.Msg {
		file, err := os.CreateTemp(root, ".opera-paste-*.png")
		if err != nil {
			return pastedImageSavedMsg{err: err}
		}
		path := file.Name()
		if _, err = file.Write(data); err == nil {
			err = file.Sync()
		}
		closeErr := file.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			_ = os.Remove(path)
			return pastedImageSavedMsg{err: err}
		}
		return pastedImageSavedMsg{path: path}
	}
}

func removePastedImages(paths []string, root string) {
	for _, path := range paths {
		absolute, err := filepath.Abs(path)
		if err != nil || filepath.Dir(absolute) != filepath.Clean(root) || !strings.HasPrefix(filepath.Base(absolute), ".opera-paste-") {
			continue
		}
		_ = os.Remove(absolute)
	}
}

// The badge belongs to the prompt, never to the submitted text or history.
func (m model) attachmentPrompt() string {
	n := len(m.attachments) + len(m.pastedImages)
	if n == 0 || m.width < 24 || m.approval != nil {
		return "› "
	}
	label := "clipboard.png"
	if len(m.attachments) > 0 {
		label = activityPreview(filepath.Base(m.attachments[0].Path))
	}
	if n > 1 {
		label += fmt.Sprintf(" +%d", n-1)
	}
	return "› [" + ansi.Truncate(label, min(26, m.width/3), "…") + "] "
}

func (m model) attachmentPreviewView() string {
	if m.width < 48 || m.height < 26 || m.run.stream != nil {
		return ""
	}
	for _, item := range m.attachments {
		if item.Inline != "" {
			return item.Inline + strings.Repeat("\n", 5)
		}
	}
	return ""
}

func (m *model) prepareAttachmentPreviews() {
	used := false
	for i := range m.attachments {
		item := &m.attachments[i]
		item.Inline = ""
		if used || item.Kind != "image" || m.imageProtocol == imageProtocolNone || len(item.Data) == 0 {
			item.Data = nil
			continue
		}
		if graphic, ok := renderInlineImage(*item, m.imageProtocol, 20, 5); ok && len(graphic) <= 1<<20 {
			item.Inline = graphic
			used = true
		}
		item.Data = nil
	}
}

func renderInlineImage(item AttachmentPreview, protocol imageProtocol, columns, rows int) (string, bool) {
	if len(item.Data) == 0 || columns < 8 || rows < 2 {
		return "", false
	}
	switch protocol {
	case imageProtocolITerm:
		sequence := ansi.ITerm2(iterm2.File{
			Name: "Opera attachment", Size: int64(len(item.Data)), Width: iterm2.Cells(columns), Height: iterm2.Cells(rows),
			Inline: true, DoNotMoveCursor: true, Content: []byte(base64.StdEncoding.EncodeToString(item.Data)),
		})
		return sequence, true
	case imageProtocolKitty:
		decoded, _, err := image.Decode(bytes.NewReader(item.Data))
		if err != nil {
			return "", false
		}
		var out strings.Builder
		err = kitty.EncodeGraphics(&out, decoded, &kitty.Options{
			Action: kitty.TransmitAndPut, Format: kitty.PNG, Columns: columns, Rows: rows,
			DoNotMoveCursor: true, Quiet: 2,
		})
		return out.String(), err == nil
	default:
		return "", false
	}
}

func formatBytes(size int) string {
	if size < 1024 {
		return fmt.Sprintf("%d B", size)
	}
	return fmt.Sprintf("%.1f KiB", float64(size)/1024)
}

// NO_COLOR removes style escapes while retaining trusted inline-image protocol
// sequences generated by this package.
func stripColorKeepGraphics(content string) string {
	type sequence struct{ token, value string }
	var saved []sequence
	for index := 0; ; {
		kittyStart := strings.Index(content[index:], "\x1b_G")
		itermStart := strings.Index(content[index:], "\x1b]1337;")
		start, end := -1, -1
		if kittyStart >= 0 && (itermStart < 0 || kittyStart < itermStart) {
			start = index + kittyStart
			if terminator := strings.Index(content[start+3:], "\x1b\\"); terminator >= 0 {
				end = start + 3 + terminator + 2
			}
		} else if itermStart >= 0 {
			start = index + itermStart
			if terminator := strings.IndexByte(content[start:], '\a'); terminator >= 0 {
				end = start + terminator + 1
			}
		}
		if start < 0 || end < 0 {
			break
		}
		token := fmt.Sprintf("OPERA_GRAPHIC_SEQUENCE_%d_TOKEN", len(saved))
		saved = append(saved, sequence{token: token, value: content[start:end]})
		content = content[:start] + token + content[end:]
		index = start + len(token)
	}
	content = ansi.Strip(content)
	for _, item := range saved {
		content = strings.ReplaceAll(content, item.token, item.value)
	}
	return content
}

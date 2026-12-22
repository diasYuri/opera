package cli

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"time"
)

// ReadClipboardImage is the CLI adapter for the UI's clipboard capability.
func (s *chatSession) ReadClipboardImage(parent context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		const script = `import AppKit
let board = NSPasteboard.general
let source = board.data(forType: .png) ?? board.data(forType: .tiff) ?? board.data(forType: .jpeg)
guard let data = source, let bitmap = NSBitmapImageRep(data: data), let png = bitmap.representation(using: .png, properties: [:]) else { exit(2) }
try FileHandle.standardOutput.write(contentsOf: png)`
		cmd = exec.CommandContext(ctx, "swift", "-e", script)
	case "linux":
		if _, err := exec.LookPath("wl-paste"); err == nil {
			cmd = exec.CommandContext(ctx, "wl-paste", "--no-newline", "--type", "image/png")
		} else {
			cmd = exec.CommandContext(ctx, "xclip", "-selection", "clipboard", "-t", "image/png", "-o")
		}
	default:
		return nil, fmt.Errorf("image clipboard is unsupported on %s", runtime.GOOS)
	}
	return cmd.Output()
}

func (s *chatSession) ReadClipboardText(parent context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(ctx, "pbpaste", "-Prefer", "txt")
	case "linux":
		if _, err := exec.LookPath("wl-paste"); err == nil {
			cmd = exec.CommandContext(ctx, "wl-paste", "--no-newline", "--type", "text/plain")
		} else if _, err := exec.LookPath("xclip"); err == nil {
			cmd = exec.CommandContext(ctx, "xclip", "-selection", "clipboard", "-o", "-t", "UTF8_STRING")
		} else {
			return "", fmt.Errorf("system clipboard is unavailable: install wl-clipboard or xclip")
		}
	case "windows":
		cmd = exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "[Console]::OutputEncoding=[System.Text.UTF8Encoding]::new($false); [Console]::Out.Write((Get-Clipboard -Format Text -Raw))")
	default:
		return "", fmt.Errorf("text clipboard is unsupported on %s", runtime.GOOS)
	}
	data, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("read system clipboard: %w", err)
	}
	return string(data), nil
}

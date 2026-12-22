---
name: Opera
description: A minimal local coding conversation in the terminal.
typography:
  label:
    fontWeight: 700
spacing:
  content-inset: "2ch"
components:
  composer:
    width: "100%"
  session-title:
    typography: "{typography.label}"
  authored-message:
    width: "100%"
---

# Design System: Opera

## Overview

**Creative North Star: "Quiet terminal conversation"**

Opera is a quiet terminal conversation: authored text carries the work, a borderless composer marks the next action, and session context stays close to the input. Libreto keeps the conversation in the foreground. A single line identifies the workspace, and a muted line summarizes consecutive operations. Details remain available on demand.

The terminal owns the font, foreground and background. Hierarchy comes from whitespace, author markers, restrained foreground accents and explicit state words. Messages remain in an independently scrollable viewport; temporary viewers borrow focus and return it to the composer.

**Key Characteristics:**
- Fullscreen alternate terminal surface with independent history
- One column, aligned message bodies and a growing composer
- Keyboard-first controls and textual states
- Motion only during active execution

## Colors

Libreto uses restrained foreground accents. The terminal supplies the canvas and body text. Only user messages and the composer receive neutral full-width tints. The source of truth for ANSI 256 indexes is `internal/ui/tui/theme.go`.

System pairs mist blue with sand. Midnight uses lavender, Ocean uses turquoise, Forest uses sage, Sunset uses peach and rose, and Mono uses grayscale. All six follow the terminal background. Dark and Light pin the System palette to one variant.

Use the accent for the session mark, cursor, selection and Markdown headings. Each theme pairs headings with a complementary bold foreground for strong text, a distinct inline code color and a shared color for underlined links and list markers. System uses turquoise, sand and blue for these roles. Sunset uses rose, green and blue. Body text keeps the terminal foreground. Use the secondary color for modes and muted gray for metadata. Warnings include explicit review text. Additions and removals keep their signs. Fenced code uses matching named syntax styles, with plain code for Mono. Changing palettes invalidates rendered Markdown even when the terminal brightness stays the same.

Check foreground contrast against the reference composer tint (ANSI 235 dark, 254 light) and user text against its own tint (236 dark, 253 light). The design target is 4.5:1 on these reference surfaces. Terminal remapping and custom backgrounds can change the result.

**The Text Before Color Rule.** Every meaningful state has a readable text label when color is disabled.

`NO_COLOR` disables styling by presence, including an empty value. Light/dark detection changes the palette without changing the layout.

## Typography

The terminal supplies the monospace font, size, line height and glyph rendering. Do not prescribe a web font or simulate a separate display scale. A bold session name and temporary-view titles establish hierarchy; normal text carries messages, and secondary text carries context. The frontmatter records the bold label role only.

Authored messages use the available terminal width, reduced by the content insets. The `ch` units in portable tokens describe terminal column measures, not browser font specifications.

## Layout

Use one column with a two-column content inset where space permits. The live content width is terminal width minus four columns, clamped to at least one. The user message and composer span the terminal. Their prompts occupy the first two columns. Align response text, continuation lines, timing and footer text with the input text. Keep one blank row between authored blocks. At 16 rows or more, add one row of inner padding above and below user messages and the composer.

Use the alternate screen for interactive chat and restore the prior terminal surface on exit. A compact header identifies Opera. The message viewport fills all rows between the header and the fixed composer region, including during streaming. Mouse wheel over history and PageUp/PageDown scroll only that viewport. Ctrl+End follows the latest output; new output preserves a reader’s position when scrolled up. Resize preserves the draft and navigation. On very small terminals, reduce history and auxiliary rows before hiding editable input.

The composer grows from one to five rows, further constrained by terminal height. Keep two rows below the composer. Align model and project with the input text, and align context usage and shortcuts to the right. Drop trailing hints that do not fit. Preserve the most relevant action first. Clip long context and constrained views to the available dimensions.

## Elevation & Depth

Everything shares the native terminal plane. No shadows, floating cards or overlay depth. Temporary lists, viewers and forms use the full terminal, with their content between the title and keyboard shortcuts. Closing them restores the chat's focus and draft.

## Shapes

The composer has no borders or horizontal rules. A `›` prompt identifies input. Selection uses a left marker and bold accent text. Avoid decorative enclosing boxes around the conversation.

## Components

- **Session banner:** show `◯ Opera` and right-align the build version if space remains. Temporary views and short terminals use one title row.
- **First prompt:** offer `/login` when no model is configured. Otherwise offer `/resume` with the most recent redacted session title and time when available. Remove the suggestions when editing starts or history appears.
- **Composer:** Bubbles textarea with the `›` prompt, one-to-five-row growth and a steady virtual cursor. Drafts beginning with `!` use the warning foreground to identify a direct shell command before submission. For a single-line draft, `↑` recalls the previous prompt and `↓` advances through history when the cursor is at its boundary. In multiline drafts, both arrows move through the text; the textarea scrolls internally after five visible rows. Enter sends; Shift+Enter, Alt+Enter or Ctrl+J inserts a newline. Bracketed paste inserts without submitting.
- **Queued messages and attachments:** show the first queued message and remaining count in one line. Put a bounded filename badge inside the prompt. Keep this decoration out of the draft, history and submission. Use the footer for the attachment count.
- **Navigation:** `/help` filters the command catalog. Enter stages a command in the composer. Use `/tree` for session relationships and checkpoint previews. The theme selector previews one palette at a time with arrow keys. Enter saves and Esc cancels.
- **Authored message:** use `›` for user messages and `•` for responses, including without color. Keep each completed response once per checkpoint. Show elapsed time and local completion time below successful responses observed in this chat. Do not infer timings for restored messages.
- **Copy and paste:** use the terminal's native text selection. While mouse reporting is active, hold the terminal's bypass modifier while dragging; iTerm2 uses Option and WezTerm uses Shift by default. On macOS, `⌘+C` copies the selection and `⌘+V` pastes text into the composer. Image paste remains available as an attachment.
- **Context footer:** pair the model, reasoning effort and any non-default mode with estimated input and window size (`~12.4k / 128k tokens`). Show `— tokens` until measured. On the second row, pair the home-relative workspace path and Git branch in parentheses with `/help` at rest and contextual hints while editing, scrolling or running. Omit unavailable Git metadata. Shorten paths from the left and drop secondary hints and window capacity before clipping the model, branch or token count.
- **Activity status:** words identify running/tool/approval/failure states. During execution only, a spinner and Harmonica spring drive an indeterminate trace at 20 frames per second. `--no-motion` removes both; idle chat has no activity timer or blinking cursor. Never add simulated typing delays.
- **Activity display:** Auto is the default. It retains authored comments and responses and condenses consecutive tool calls to one unnumbered line. Full keeps the detailed transcript. Show `Thinking…` until the provider streams thinking text. Render that text as a distinct, muted block in the scrollable conversation. Collapse it to `Thought` as the next activity begins. Show the first line of incoming assistant text in the response position. Replace the preview with the confirmed message. The status row is reserved for operational updates. Ctrl+O opens activity details. Hidden uses a generic running status. Responses, approval requests and run errors keep their normal presentation.
- **Interactive questions** take keyboard focus above the composer. Keep the draft visible, summarize todos with progress and the current task, and separate background activity from the question with one blank row when space allows. Show details under the selected option only. Restore the usual task layout and composer shortcuts when the question closes.
- **Parallel work:** show the task tree above the composer and running subagents below it, under `Subagents · N running` (use `open` for mixed states). Indent rows by two columns. Align bold names and right-aligned elapsed times in columns with a two-space gap. For running children, append a muted middle dot and the first line of the delegated objective (up to 60 columns) when available. Keep it stable across tool events. Highlight failures and approval requests. Use secondary digits and muted units (`10s`, `1m 20s`, `1h 04m`). Keep supervision details in `/agents`. Compact the agent list as space shrinks. The transcript activity setting does not collapse these controls. Full shows counts from observed results on completed replies. A write count measures operations, not unique files. Do not infer test success from shell output.
- **Approval:** select review first. Present the proposed changes before arguments, preserving textual diff markers. Use contextual hunks when a bounded write preview includes both versions. Otherwise retain the supplied preview. On short screens the decision borrows the full surface and keeps the draft. If choices cannot fit, Enter only opens review. Require explicit selection of Allow once or Deny operation.
- **Cancellation:** `Esc` in the main composer cancels an active response. In temporary selectors and viewers it closes the current surface and restores composer focus.
- **Model selector and detail viewer:** Bubbles list/viewport fill the available rows. Arrows and page keys navigate or scroll. In lists, `/` starts filtering and Enter applies the filter. Esc cancels filter editing or returns from the viewer.
- **Error summary:** short recovery text in the conversation; `/details` retains full diagnostics and available run/state/checkpoint metadata. Prefer useful provider messages over transport noise.
- **Accessible chat:** append-only canonical input without raw-mode cursor movement or periodic redraw. Use `--accessible --no-motion`; preserve the documented command alternatives in [accessibility.md](docs/accessibility.md).

Bubble Tea v2 owns presentation updates, Bubbles provides interaction primitives, Lip Gloss renders terminal styling, and Harmonica supplies active spring motion. The visual source is `internal/ui/tui/{layout,theme,chat,errors}.go`.

## Do's and Don'ts

### Do:
- **Do** preserve the terminal background and restore the previous screen on exit.
- **Do** keep distinct author markers and explicit state text without color. Accessible chat uses textual author labels.
- **Do** keep full diagnostics and run metadata available through `/details`.
- **Do** return focus to the composer when a temporary viewer closes.

### Don't:
- **Don't** add side borders, filled cards or a permanent dashboard around chat.
- **Don't** animate idle chat or imply a completion percentage.
- **Don't** require color, animation or raw-mode interaction for the accessible path.

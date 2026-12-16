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
    width: "100ch"
---

# Design System: Opera

## Overview

**Creative North Star: "Quiet terminal conversation"**

Opera is a quiet terminal conversation: authored text carries the work, a borderless composer marks the next action, and session context stays close to the input. Codex and pi are the confirmed visual references; minimalism is the chosen direction.

The terminal owns the font, foreground and background. Hierarchy comes from whitespace, author markers, restrained foreground accents and explicit state words. Messages remain in an independently scrollable viewport; temporary viewers borrow focus and return it to the composer.

**Key Characteristics:**
- Fullscreen alternate terminal surface with independent history
- One column, aligned message bodies and a growing composer
- Keyboard-first controls and textual states
- Motion only during active execution

## Colors

Color is a sparse, low-saturation foreground aid. `internal/ui/tui/theme.go` is authoritative for ANSI palette indexes; these are terminal colors, not CSS colors, so the frontmatter deliberately has no invented hex palette.

- **Primary — washed blue-gray:** accent foreground, session mark, composer prompt and selection. ANSI 67 for light terminals; ANSI 109 for dark terminals.
- **Model — muted ochre:** the active model and reasoning level in session context. ANSI 137 for light terminals; ANSI 179 for dark terminals.
- **Workspace — green:** the active workspace in session context, using the success token.
- **Mode — secondary accent:** the active mode uses the info token and follows the selected theme.
- **Neutral — secondary gray:** context separators, shortcut descriptions and placeholders. ANSI 240 for light terminals; ANSI 245 for dark terminals. Body text inherits the terminal foreground.
- **Warning — soft ochre:** approval state foregrounds. ANSI 137 for light terminals; ANSI 179 for dark terminals. States also have explicit text.

**The Terminal Ownership Rule.** Inherit the terminal canvas. Only the user message and composer have full-width neutral tints. Use ANSI 237 and 236 respectively on dark terminals, 253 and 254 on light terminals.

**The Text Before Color Rule.** Every meaningful state has a readable text label when color is disabled.

`NO_COLOR` disables styling by presence, including an empty value. Light/dark detection changes the palette without changing the layout.

## Typography

The terminal supplies the monospace font, size, line height and glyph rendering. Do not prescribe a web font or simulate a separate display scale. A bold session name and temporary-view titles establish hierarchy; normal text carries messages, and secondary text carries context. The frontmatter records the bold label role only.

Authored messages wrap at a maximum of 100 terminal columns, reduced to fit the current width. The `ch` units in portable tokens describe terminal column measures, not browser font specifications.

## Layout

Use one column with a two-column content inset where space permits. The live content width is terminal width minus four columns, clamped to at least one. The user message and composer span the terminal. Their prompts occupy the first two columns. Align response text, continuation lines, timing and footer text with the input text. Keep one blank row between authored blocks. At 16 rows or more, add one row of inner padding above and below user messages and the composer.

Use the alternate screen for interactive chat and restore the prior terminal surface on exit. A compact header identifies Opera. The message viewport fills all rows between the header and the fixed composer region, including during streaming. Mouse wheel over history and PageUp/PageDown scroll only that viewport. Ctrl+End follows the latest output; new output preserves a reader’s position when scrolled up. Resize preserves the draft and navigation. On very small terminals, reduce history and auxiliary rows before hiding editable input.

The composer grows from one to five rows, further constrained by terminal height. Put the model, reasoning level and workspace immediately below it, followed by shortcuts for the current state. Drop trailing hints that do not fit. Preserve the most relevant action first. Clip long context and constrained views to the available dimensions.

## Elevation & Depth

Everything shares the native terminal plane. No shadows, floating cards or overlay depth. Temporary lists, viewers and forms use the full terminal, with their content between the title and keyboard shortcuts. Closing them restores the chat's focus and draft.

## Shapes

The composer has no borders or horizontal rules. A `›` prompt identifies input. Selection uses a left marker and bold accent text. Avoid decorative enclosing boxes around the conversation.

## Components

- **Session banner:** show Opera and its build version, then the workspace path with the home directory abbreviated. Shorten long paths from the left. Temporary views and short terminals use one title row.
- **Composer:** Bubbles textarea with the `›` prompt, one-to-five-row growth and a steady virtual cursor. Drafts beginning with `!` use the warning foreground to identify a direct shell command before submission. For a single-line draft, `↑` recalls the previous prompt and `↓` advances through history when the cursor is at its boundary. In multiline drafts, both arrows move through the text; the textarea scrolls internally after five visible rows. Enter sends; Shift+Enter, Alt+Enter or Ctrl+J inserts a newline. Bracketed paste inserts without submitting.
- **Authored message:** use `›` for user messages and `•` for responses, including without color. Keep each completed response once per checkpoint. Show elapsed time and local completion time below successful responses observed in this chat. Do not infer timings for restored messages.
- **Context footer:** model and effort, workspace and any non-default mode. Show `/help` at rest and contextual hints while editing, scrolling or running. Truncate context when needed.
- **Activity status:** words identify running/tool/approval/failure states. During execution only, a spinner and Harmonica spring drive an indeterminate trace at 20 frames per second. `--no-motion` removes both; idle chat has no activity timer or blinking cursor. Never add simulated typing delays.
- **Activity display:** Full keeps the detailed transcript. Auto keeps authored comments and responses in the conversation, with subdued `Thought` and tool-count rows in chronological order. Show `Thinking…` until the provider streams thinking text. Render that text as a distinct, muted block in the scrollable conversation. Collapse it to `Thought` as the next activity begins. Show the first line of incoming assistant text in the response position. Replace the preview with the confirmed message. The status row is reserved for operational updates. Ctrl+O opens activity details. Hidden uses a generic running status. Responses, approval requests and run errors keep their normal presentation.
- **Interactive questions** take keyboard focus above the composer. Keep the draft visible, summarize todos with progress and the current task, and separate background activity from the question with one blank row when space allows. Show details under the selected option only. Restore the full task list and composer shortcuts when the question closes.
- **Cancellation:** `Esc` in the main composer cancels an active response. In temporary selectors and viewers it closes the current surface and restores composer focus.
- **Model selector and detail viewer:** Bubbles list/viewport fill the available rows. Arrows and page keys navigate or scroll; Esc restores the composer. Review approval arguments and changes before closing details and using `/approve` or `/deny`.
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

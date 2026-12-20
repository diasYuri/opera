package execution

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode"

	"github.com/diasYuri/opera/internal/modules/records"
)

const boardBucket = "subagent_boards"

var (
	boardANSI       = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07]*(?:\x07|\x1b\\))`)
	boardBearer     = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/-]+=*`)
	boardSecretLike = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{20,}|gh[pousr]_[A-Za-z0-9_]{20,})\b`)
	boardKeyValue   = regexp.MustCompile(`(?i)(["']?(?:api[_-]?key|access[_-]?token|refresh[_-]?token|id[_-]?token|client[_-]?secret|private[_-]?key|authorization|auth|token|password|passwd|secret|credential|cookie)["']?\s*[:=]\s*)(?:"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\s,;}\]]+)`)
)

var ErrBoardNoAccess = errors.New("subagent board access denied")

type boardAccess struct {
	root string
}

// SetBoardPermission is a host-side ACL operation. It is deliberately not a
// tool: message text and a member's tool requests cannot grant board access.
func (w *Work) SetBoardPermission(ctx context.Context, root, member string, permission BoardPermission) error {
	if root == "" || member == "" {
		return errors.New("board root and member are required")
	}
	memberRoot, err := w.boardMemberRoot(ctx, member)
	if err != nil {
		return err
	}
	if memberRoot != root {
		return ErrBoardNoAccess
	}
	if member == root {
		return errors.New("board root permissions cannot be revoked")
	}
	return w.mutateBoard(ctx, root, func(state *boardState) error {
		if state.Permissions == nil {
			state.Permissions = map[string]BoardPermission{}
		}
		state.Permissions[member] = permission
		return nil
	})
}

func (w *Work) authorizeBoard(ctx context.Context, reqRunID, identityRunID string, write bool) (boardAccess, error) {
	if reqRunID == "" || identityRunID != "" && identityRunID != reqRunID {
		return boardAccess{}, ErrBoardNoAccess
	}
	if w.Service == nil {
		return boardAccess{}, ErrBoardNoAccess
	}
	w.Service.activeMu.Lock()
	_, active := w.Service.active[reqRunID]
	w.Service.activeMu.Unlock()
	if !active {
		return boardAccess{}, ErrBoardNoAccess
	}
	root, err := w.boardMemberRoot(ctx, reqRunID)
	if err != nil {
		return boardAccess{}, err
	}
	if child, err := w.child(ctx, reqRunID); err == nil && child.ParentID != "" {
		if err := w.ValidateClaim(ctx, reqRunID); err != nil {
			return boardAccess{}, err
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return boardAccess{}, err
	}
	state, _, err := w.readBoard(ctx, root)
	if err != nil {
		return boardAccess{}, err
	}
	permission := BoardPermission{Read: true, Write: true}
	if reqRunID != root {
		if configured, ok := state.Permissions[reqRunID]; ok {
			permission = configured
		}
	}
	if write && !permission.Write || !write && !permission.Read {
		return boardAccess{}, ErrBoardNoAccess
	}
	return boardAccess{root: root}, nil
}

// boardMemberRoot follows only durable parent links. Runtime authorization is
// checked separately by authorizeBoard, so this also supports host ACL changes
// for a member that is currently offline.
func (w *Work) boardMemberRoot(ctx context.Context, member string) (string, error) {
	if member == "" {
		return "", ErrBoardNoAccess
	}
	seen := map[string]bool{}
	current := member
	for range 65 {
		if seen[current] {
			return "", errors.New("subagent parent cycle in board membership")
		}
		seen[current] = true
		child, err := w.child(ctx, current)
		if errors.Is(err, sql.ErrNoRows) {
			return current, nil
		}
		if err != nil {
			return "", err
		}
		if child.ParentID == "" {
			return "", errors.New("child has no parent in board membership")
		}
		current = child.ParentID
	}
	return "", errors.New("subagent board membership exceeds maximum depth")
}

func (w *Work) readBoard(ctx context.Context, root string) (boardState, uint64, error) {
	doc, err := w.Store.Get(ctx, boardBucket, root)
	if errors.Is(err, sql.ErrNoRows) {
		return newBoardState(root), 0, nil
	}
	if err != nil {
		return boardState{}, 0, err
	}
	if len(doc.Data) > BoardMaxTreeBytes {
		return boardState{}, 0, errors.New("stored subagent board exceeds its tree quota")
	}
	var state boardState
	if err := json.Unmarshal(doc.Data, &state); err != nil {
		return boardState{}, 0, fmt.Errorf("decode subagent board %q: %w", root, err)
	}
	if state.SchemaVersion != 1 || state.TreeRoot != root {
		return boardState{}, 0, errors.New("subagent board schema or tree identity is invalid")
	}
	if state.Messages == nil {
		state.Messages = []BoardMessage{}
	}
	if state.Posts == nil {
		state.Posts = map[string]boardPostRecord{}
	}
	if state.Cursors == nil {
		state.Cursors = map[string]boardCursor{}
	}
	if state.Permissions == nil {
		state.Permissions = map[string]BoardPermission{}
	}
	return state, doc.Version, nil
}

func (w *Work) mutateBoard(ctx context.Context, root string, change func(*boardState) error) error {
	return w.mutateBoardChecked(ctx, root, nil, change)
}

func (w *Work) mutateBoardForMember(ctx context.Context, access boardAccess, member string, write bool, change func(*boardState) error) error {
	return w.mutateBoardChecked(ctx, access.root, func() error {
		current, err := w.authorizeBoard(ctx, member, member, write)
		if err != nil {
			return err
		}
		if current.root != access.root {
			return ErrBoardNoAccess
		}
		return nil
	}, change)
}

func (w *Work) mutateBoardChecked(ctx context.Context, root string, authorize func() error, change func(*boardState) error) error {
	if _, ok := w.Store.(versionedRecords); !ok {
		return errors.New("subagent board requires a versioned record store")
	}
	for range 64 {
		if err := ctx.Err(); err != nil {
			return err
		}
		state, version, err := w.readBoard(ctx, root)
		if err != nil {
			return err
		}
		if err := change(&state); err != nil {
			return err
		}
		encoded, err := json.Marshal(state)
		if err != nil {
			return err
		}
		if len(encoded) > BoardMaxTreeBytes {
			return fmt.Errorf("subagent board tree quota exceeded (%d bytes)", BoardMaxTreeBytes)
		}
		if authorize != nil {
			if err := authorize(); err != nil {
				return err
			}
		}
		if err := w.Store.(versionedRecords).CAS(ctx, boardBucket, root, version, state); errors.Is(err, records.ErrConflict) {
			runtime.Gosched()
			continue
		} else if err != nil {
			return err
		}
		return nil
	}
	return records.ErrConflict
}

func (w *Work) postBoardMessage(ctx context.Context, access boardAccess, sender, operation string, input boardPostInput) (BoardPostReceipt, error) {
	body := sanitizeBoardText(input.Body)
	if strings.TrimSpace(body) == "" {
		return BoardPostReceipt{}, errors.New("subagent board message body is required")
	}
	if len(body) > BoardMaxMessageBytes {
		return BoardPostReceipt{}, fmt.Errorf("subagent board message exceeds %d bytes", BoardMaxMessageBytes)
	}
	if operation == "" || len(operation) > 256 {
		return BoardPostReceipt{}, errors.New("subagent board post requires a bounded idempotency key")
	}
	if input.Kind == "" {
		input.Kind = "finding"
	}
	switch input.Kind {
	case "finding", "decision", "blocker", "question":
	default:
		return BoardPostReceipt{}, errors.New("subagent board kind must be finding, decision, blocker, or question")
	}
	if len(input.To) > 128 {
		return BoardPostReceipt{}, errors.New("subagent board recipient is too long")
	}
	if input.To != "" {
		recipientRoot, err := w.boardMemberRoot(ctx, input.To)
		if err != nil || recipientRoot != access.root {
			return BoardPostReceipt{}, ErrBoardNoAccess
		}
	}
	input.Body = body
	fingerprintBytes, err := json.Marshal(struct {
		Sender string         `json:"sender"`
		Input  boardPostInput `json:"input"`
	}{sender, input})
	if err != nil {
		return BoardPostReceipt{}, err
	}
	fingerprint := digestHex(fingerprintBytes)
	opKey := sender + ":" + digestHex([]byte(operation))
	var receipt BoardPostReceipt
	err = w.mutateBoardForMember(ctx, access, sender, true, func(state *boardState) error {
		if err := boardStatePermission(state, sender, true); err != nil {
			return err
		}
		if old, ok := state.Posts[opKey]; ok {
			if old.Fingerprint != fingerprint {
				return errors.New("subagent board idempotency key was reused with a different message")
			}
			receipt = old.Receipt
			return nil
		}
		if input.ReplyTo != "" {
			found := false
			for _, message := range state.Messages {
				if message.ID == input.ReplyTo && (message.Recipient == "" || message.Recipient == sender || message.Sender == sender) {
					found = true
					break
				}
			}
			if !found {
				return errors.New("subagent board reply target is unavailable")
			}
		}
		state.NextSequence++
		now := time.Now().UTC()
		messageID := fmt.Sprintf("%s:%d", access.root, state.NextSequence)
		message := BoardMessage{ID: messageID, Sequence: state.NextSequence, Sender: sender, Recipient: input.To, Kind: input.Kind, Body: input.Body, ReplyTo: input.ReplyTo, CreatedAt: now}
		state.Messages = append(state.Messages, message)
		receipt = BoardPostReceipt{MessageID: messageID, Sequence: state.NextSequence, CreatedAt: now}
		state.Posts[opKey] = boardPostRecord{Fingerprint: fingerprint, Receipt: receipt}
		return nil
	})
	return receipt, err
}

func (w *Work) readBoardPage(ctx context.Context, access boardAccess, member string, acknowledge *uint64, limit int) (BoardPage, error) {
	if limit <= 0 {
		limit = BoardMaxPageSize
	}
	if limit > BoardMaxPageSize {
		return BoardPage{}, fmt.Errorf("subagent board page limit exceeds %d", BoardMaxPageSize)
	}
	var page BoardPage
	err := w.mutateBoardForMember(ctx, access, member, false, func(state *boardState) error {
		if err := boardStatePermission(state, member, false); err != nil {
			return err
		}
		cursor := state.Cursors[member]
		if acknowledge != nil {
			switch {
			case *acknowledge < cursor.Acknowledged:
				return errors.New("subagent board cursor cannot move backwards")
			case *acknowledge == cursor.Acknowledged:
			case *acknowledge != cursor.Delivered:
				return errors.New("subagent board cursor was not delivered to this member")
			default:
				cursor.Acknowledged = *acknowledge
			}
		}
		page = BoardPage{Messages: make([]BoardMessage, 0, min(limit, len(state.Messages))), Cursor: cursor.Acknowledged}
		scanned := cursor.Acknowledged
		for _, message := range state.Messages {
			if message.Sequence <= cursor.Acknowledged {
				continue
			}
			if message.Sequence > scanned {
				scanned = message.Sequence
			}
			if message.Recipient != "" && message.Recipient != member {
				continue
			}
			if len(page.Messages) == limit {
				scanned = message.Sequence - 1
				break
			}
			candidate := BoardPage{Messages: append(append([]BoardMessage(nil), page.Messages...), message), Cursor: message.Sequence}
			encoded, err := json.Marshal(candidate)
			if err != nil {
				return err
			}
			if len(encoded) > BoardMaxContextBytes {
				scanned = message.Sequence - 1
				break
			}
			page = candidate
		}
		if len(page.Messages) < limit && scanned > page.Cursor {
			candidate := page
			candidate.Cursor = scanned
			encoded, err := json.Marshal(candidate)
			if err != nil {
				return err
			}
			if len(encoded) <= BoardMaxContextBytes {
				page = candidate
			}
		}
		cursor.Delivered = page.Cursor
		state.Cursors[member] = cursor
		return nil
	})
	return page, err
}

func boardStatePermission(state *boardState, member string, write bool) error {
	permission := BoardPermission{Read: true, Write: true}
	if member != state.TreeRoot {
		if configured, ok := state.Permissions[member]; ok {
			permission = configured
		}
	}
	if write && !permission.Write || !write && !permission.Read {
		return ErrBoardNoAccess
	}
	return nil
}

// BoardNotifications returns a bounded, unacknowledged page for the next
// provider safe point. It neither acknowledges the messages nor starts a run.
func (w *Work) BoardNotifications(ctx context.Context, runID string) ([]BoardMessage, error) {
	access, err := w.authorizeBoard(ctx, runID, runID, false)
	if err != nil {
		return nil, err
	}
	state, _, err := w.readBoard(ctx, access.root)
	if err != nil {
		return nil, err
	}
	if err := boardStatePermission(&state, runID, false); err != nil {
		return nil, err
	}
	cursor := state.Cursors[runID].Acknowledged
	messages := make([]BoardMessage, 0)
	bytesUsed := 0
	for _, message := range state.Messages {
		if message.Sequence <= cursor || message.Recipient != "" && message.Recipient != runID {
			continue
		}
		if len(messages) == BoardMaxPageSize || bytesUsed+len(message.Body) > BoardMaxContextBytes {
			break
		}
		messages = append(messages, message)
		bytesUsed += len(message.Body)
	}
	return messages, nil
}

func sanitizeBoardText(text string) string {
	text = strings.ToValidUTF8(text, "�")
	text = boardANSI.ReplaceAllString(text, "")
	var clean strings.Builder
	for _, r := range text {
		if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
			continue
		}
		clean.WriteRune(r)
	}
	text = clean.String()
	text = boardBearer.ReplaceAllString(text, "Bearer [REDACTED]")
	text = boardSecretLike.ReplaceAllString(text, "[REDACTED]")
	text = boardKeyValue.ReplaceAllStringFunc(text, func(value string) string {
		parts := boardKeyValue.FindStringSubmatch(value)
		if len(parts) == 0 {
			return "[REDACTED]"
		}
		return parts[1] + `"[REDACTED]"`
	})
	return text
}

func digestHex(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}

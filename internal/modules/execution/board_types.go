package execution

import "time"

const (
	BoardMaxMessageBytes = 4 * 1024
	BoardMaxPageSize     = 32
	BoardMaxTreeBytes    = 1 * 1024 * 1024
	BoardMaxContextBytes = 16 * 1024
)

type BoardPermission struct {
	Read  bool `json:"read"`
	Write bool `json:"write"`
}

type BoardMessage struct {
	ID        string    `json:"id"`
	Sequence  uint64    `json:"sequence"`
	Sender    string    `json:"sender"`
	Recipient string    `json:"recipient,omitempty"`
	Kind      string    `json:"kind"`
	Body      string    `json:"body"`
	ReplyTo   string    `json:"reply_to,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

type BoardPostReceipt struct {
	MessageID string    `json:"message_id"`
	Sequence  uint64    `json:"sequence"`
	CreatedAt time.Time `json:"created_at"`
}

type BoardPage struct {
	Messages []BoardMessage `json:"messages"`
	Cursor   uint64         `json:"cursor"`
}

type boardCursor struct {
	Acknowledged uint64 `json:"acknowledged,omitempty"`
	Delivered    uint64 `json:"delivered,omitempty"`
}

type boardPostRecord struct {
	Fingerprint string           `json:"fingerprint"`
	Receipt     BoardPostReceipt `json:"receipt"`
}

type boardState struct {
	SchemaVersion int                        `json:"schema_version"`
	TreeRoot      string                     `json:"tree_root"`
	NextSequence  uint64                     `json:"next_sequence"`
	Messages      []BoardMessage             `json:"messages,omitempty"`
	Posts         map[string]boardPostRecord `json:"posts,omitempty"`
	Cursors       map[string]boardCursor     `json:"cursors,omitempty"`
	Permissions   map[string]BoardPermission `json:"permissions,omitempty"`
}

func newBoardState(root string) boardState {
	return boardState{
		SchemaVersion: 1,
		TreeRoot:      root,
		Posts:         map[string]boardPostRecord{},
		Cursors:       map[string]boardCursor{},
		Permissions:   map[string]BoardPermission{},
	}
}

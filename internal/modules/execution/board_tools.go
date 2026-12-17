package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/diasYuri/y/pkg/tools"
)

func isBoardTool(name string) bool { return name == "subagent_post" || name == "subagent_read" }

type boardPostInput struct {
	Body    string `json:"body"`
	Kind    string `json:"kind,omitempty"`
	To      string `json:"to,omitempty"`
	ReplyTo string `json:"reply_to,omitempty"`
}

type boardOperationKey struct{}

// RegisterBoard installs the host-authorized collaboration tools. The guard and board ACLs restrict each operation.
func (w *Work) RegisterBoard(registry *tools.Registry) error {
	if w == nil || w.Store == nil || w.Service == nil {
		return errors.New("subagent board requires a configured work service and durable store")
	}
	if _, ok := w.Store.(versionedRecords); !ok {
		return errors.New("subagent board requires a versioned record store")
	}
	if registry == nil {
		return errors.New("subagent board requires a tool registry")
	}
	for _, name := range []string{"subagent_post", "subagent_read"} {
		if _, _, exists := registry.Get(name); exists {
			return errors.New("subagent board tool is already registered: " + name)
		}
	}
	if err := registry.AddExecutionMiddleware(func(ctx context.Context, req tools.ToolRequest, _ tools.ToolDescriptor, next tools.ToolExecutionNext) (tools.ToolResponse, error) {
		// The SDK registry replays completed operations by idempotency key before
		// the handler can compare payload fingerprints. Board-level CAS owns that
		// contract, so bypass only the SDK replay for these two tools.
		if isBoardTool(req.Name) {
			if req.IdempotencyKey != "" {
				ctx = context.WithValue(ctx, boardOperationKey{}, req.IdempotencyKey)
			}
			req.IdempotencyKey = ""
		}
		return next(ctx, req)
	}); err != nil {
		return err
	}
	postSchema := json.RawMessage(`{"type":"object","properties":{"body":{"type":"string"},"kind":{"type":"string","enum":["finding","decision","blocker","question"]},"to":{"type":"string"},"reply_to":{"type":"string"}},"required":["body"],"additionalProperties":false}`)
	if err := registry.Add(tools.ToolDescriptor{
		Name: "subagent_post", Description: "Post a durable finding, decision, blocker, or question to this execution tree. Messages never change task state or authorize effects.", InputSchema: postSchema, Sensitive: true,
	}, tools.ToolHandlerFunc(w.handleBoardPost)); err != nil {
		return err
	}
	readSchema := json.RawMessage(`{"type":"object","properties":{"cursor":{"type":"integer","minimum":0},"limit":{"type":"integer","minimum":1,"maximum":32}},"additionalProperties":false}`)
	if err := registry.Add(tools.ToolDescriptor{
		Name: "subagent_read", Description: "Read durable messages visible to this tree member and acknowledge the prior page with its cursor.", InputSchema: readSchema, Sensitive: true,
	}, tools.ToolHandlerFunc(w.handleBoardRead)); err != nil {
		return err
	}
	return nil
}

func (w *Work) handleBoardPost(ctx context.Context, req tools.ToolRequest) (tools.ToolResponse, error) {
	var input boardPostInput
	if err := decodeBoardArguments(req.Arguments, &input); err != nil {
		return tools.ToolResponse{}, err
	}
	access, err := w.authorizeBoard(ctx, req.RunID, req.Identity.RunID, true)
	if err != nil {
		return tools.ToolResponse{}, err
	}
	operation, _ := ctx.Value(boardOperationKey{}).(string)
	if operation == "" {
		operation = req.IdempotencyKey
	}
	if operation == "" {
		operation = req.RequestID
	}
	if operation == "" {
		operation = req.ID
	}
	receipt, err := w.postBoardMessage(ctx, access, req.RunID, operation, input)
	if err != nil {
		return tools.ToolResponse{}, err
	}
	return boardToolResponse(receipt)
}

func (w *Work) handleBoardRead(ctx context.Context, req tools.ToolRequest) (tools.ToolResponse, error) {
	var input struct {
		Cursor *uint64 `json:"cursor"`
		Limit  int     `json:"limit"`
	}
	if len(req.Arguments) > 0 {
		if err := decodeBoardArguments(req.Arguments, &input); err != nil {
			return tools.ToolResponse{}, err
		}
	}
	access, err := w.authorizeBoard(ctx, req.RunID, req.Identity.RunID, false)
	if err != nil {
		return tools.ToolResponse{}, err
	}
	page, err := w.readBoardPage(ctx, access, req.RunID, input.Cursor, input.Limit)
	if err != nil {
		return tools.ToolResponse{}, err
	}
	return boardToolResponse(page)
}

func decodeBoardArguments(raw []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("subagent board arguments contain multiple JSON values")
		}
		return err
	}
	return nil
}

func boardToolResponse(value any) (tools.ToolResponse, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return tools.ToolResponse{}, err
	}
	return tools.ToolResponse{Content: []tools.ContentBlock{{Type: tools.ContentText, Text: string(raw)}}, Details: raw}, nil
}

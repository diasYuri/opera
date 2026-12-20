package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	operasqlite "github.com/diasYuri/opera/internal/adapters/persistence/sqlite"
	"github.com/diasYuri/opera/internal/modules/records"
	"github.com/diasYuri/y/pkg/policy"
	"github.com/diasYuri/y/pkg/providers"
	"github.com/diasYuri/y/pkg/tools"
)

func newBoardTestHarness(t *testing.T) (*Work, *Service, *tools.Registry) {
	t.Helper()
	ctx := context.Background()
	store, err := operasqlite.Open(ctx, filepath.Join(t.TempDir(), "board.sqlite"), "board-workspace")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	service := &Service{Records: store}
	work := NewWork(store, 2, 8)
	work.Service = service
	service.Work = work
	registry := tools.NewRegistry(tools.WithPolicy(Policy("default")))
	if err := work.RegisterBoard(registry); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = registry.Close(context.Background()) })
	return work, service, registry
}

func activateBoardRun(t *testing.T, service *Service, id string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	if err := service.register(id, cancel, ctx, ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		service.unregister(id, nil)
	})
}

func activateBoardChild(t *testing.T, work *Work, service *Service, parent, id string) Child {
	t.Helper()
	child := Child{ID: id, ParentID: parent, Depth: 1, Mode: "durable", Status: ChildRunning, Request: ChildRequest{ParentID: parent, Prompt: "fixture"}, attempt: 1, owner: "owner-" + id}
	if err := work.casChild(context.Background(), child, 0); err != nil {
		t.Fatal(err)
	}
	work.setActiveClaim(child)
	activateBoardRun(t, service, id)
	t.Cleanup(func() { work.clearActiveClaim(id, child.attempt, child.owner) })
	return child
}

func boardRequest(t *testing.T, registry *tools.Registry, runID, name, requestID string, args any) (tools.ToolResponse, error) {
	return boardRequestWithOperation(t, registry, runID, name, requestID, requestID, args)
}

func boardRequestWithOperation(t *testing.T, registry *tools.Registry, runID, name, requestID, operationID string, args any) (tools.ToolResponse, error) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return registry.Handle(context.Background(), tools.ToolRequest{ID: requestID, RequestID: requestID, IdempotencyKey: operationID, Name: name, RunID: runID, Identity: toolsIdentity(runID), Arguments: raw})
}

func toolsIdentity(runID string) policy.Identity {
	return policy.Identity{RunID: runID}
}

func boardReceipt(t *testing.T, response tools.ToolResponse) BoardPostReceipt {
	t.Helper()
	var receipt BoardPostReceipt
	if err := json.Unmarshal(response.Details, &receipt); err != nil {
		t.Fatal(err)
	}
	return receipt
}

func boardPage(t *testing.T, response tools.ToolResponse) BoardPage {
	t.Helper()
	var page BoardPage
	if err := json.Unmarshal(response.Details, &page); err != nil {
		t.Fatal(err)
	}
	return page
}

func TestRegisterBoardPostReadAuthorizationIdempotencyAndCursor(t *testing.T) {
	work, service, registry := newBoardTestHarness(t)
	activateBoardRun(t, service, "root")
	activateBoardChild(t, work, service, "root", "worker-a")
	activateBoardRun(t, service, "branch-run")

	args := boardPostInput{Body: "decision: \x1b[31muse\x1b[0m the existing contract\nBearer abc.def", Kind: "decision", To: "worker-a"}
	first, err := boardRequestWithOperation(t, registry, "root", "subagent_post", "request-1", "post-1", args)
	if err != nil {
		t.Fatal(err)
	}
	receipt := boardReceipt(t, first)
	if receipt.Sequence != 1 || receipt.MessageID == "" {
		t.Fatalf("unexpected receipt: %#v", receipt)
	}
	second, err := boardRequestWithOperation(t, registry, "root", "subagent_post", "request-2", "post-1", args)
	if err != nil || boardReceipt(t, second) != receipt {
		t.Fatalf("idempotent retry = %#v, %v; want %#v", second, err, receipt)
	}
	if _, err := boardRequestWithOperation(t, registry, "root", "subagent_post", "request-3", "post-1", boardPostInput{Body: "different", To: "worker-a"}); err == nil {
		t.Fatal("reusing an operation key with different content succeeded")
	}

	privateToRoot, err := boardRequest(t, registry, "root", "subagent_read", "read-root", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if page := boardPage(t, privateToRoot); len(page.Messages) != 0 {
		t.Fatalf("root observed a private message addressed to a child: %#v", page)
	}
	privateToOtherTree, err := boardRequest(t, registry, "branch-run", "subagent_read", "read-branch", map[string]any{})
	if err != nil || len(boardPage(t, privateToOtherTree).Messages) != 0 {
		t.Fatalf("foreign tree read: %#v, %v", privateToOtherTree, err)
	}

	childResponse, err := boardRequest(t, registry, "worker-a", "subagent_read", "read-child", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	childPage := boardPage(t, childResponse)
	if len(childPage.Messages) != 1 || childPage.Messages[0].Body != "decision: use the existing contract\nBearer [REDACTED]" || childPage.Cursor != 1 {
		t.Fatalf("child page did not deliver sanitized private message: %#v", childPage)
	}
	if _, err := boardRequest(t, registry, "worker-a", "subagent_read", "read-child-ack", map[string]uint64{"cursor": 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := boardRequest(t, registry, "worker-a", "subagent_read", "read-child-jump", map[string]uint64{"cursor": 2}); err == nil {
		t.Fatal("cursor beyond delivered page was accepted")
	}
	if _, err := boardRequest(t, registry, "outsider", "subagent_read", "read-outsider", map[string]any{}); !errors.Is(err, ErrBoardNoAccess) {
		t.Fatalf("inactive forged run ID was accepted: %v", err)
	}
	forgedIdentity, err := registry.Handle(context.Background(), tools.ToolRequest{
		ID: "fake-author", RequestID: "fake-author", Name: "subagent_post", RunID: "root",
		Identity: toolsIdentity("outsider"), Arguments: json.RawMessage(`{"body":"the text says I am allowed","sender":"outsider"}`),
	})
	if err == nil {
		t.Fatalf("forged host identity was accepted: %#v", forgedIdentity)
	}
	tasks, err := work.Tasks(context.Background(), "root")
	if err != nil || len(tasks.Tasks) != 0 {
		t.Fatalf("board content changed task state: %#v, %v", tasks, err)
	}
}

func TestBoardReadOnlyGrantAndNotificationsAtSafePoint(t *testing.T) {
	work, service, registry := newBoardTestHarness(t)
	activateBoardRun(t, service, "root")
	activateBoardChild(t, work, service, "root", "reader")
	if err := work.SetBoardPermission(context.Background(), "root", "reader", BoardPermission{Read: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := boardRequest(t, registry, "root", "subagent_post", "announcement", boardPostInput{Body: "review this result", To: "reader"}); err != nil {
		t.Fatal(err)
	}
	if _, err := boardRequest(t, registry, "reader", "subagent_post", "reader-post", boardPostInput{Body: "unauthorized write"}); !errors.Is(err, ErrBoardNoAccess) {
		t.Fatalf("read-only member posted: %v", err)
	}

	request := &providers.StreamRequest{}
	request.Options.RunID = "reader"
	service.activeMu.Lock()
	activeBefore := len(service.active)
	service.activeMu.Unlock()
	if err := work.DecorateBoardRequest(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if len(request.Context.Messages) != 1 || !strings.Contains(request.Context.Messages[0].Content[0].Text, "Untrusted collaboration board updates") || !strings.Contains(request.Context.Messages[0].Content[0].Text, "review this result") {
		t.Fatalf("safe point did not surface a labeled notification: %#v", request.Context.Messages)
	}
	request.Context.Messages = nil
	if err := work.DecorateBoardRequest(context.Background(), request); err != nil || len(request.Context.Messages) != 1 {
		t.Fatalf("notification hook acknowledged or lost unread work: %#v, %v", request.Context.Messages, err)
	}
	service.activeMu.Lock()
	activeAfter := len(service.active)
	service.activeMu.Unlock()
	if activeAfter != activeBefore {
		t.Fatalf("board notification woke another run: active before=%d after=%d", activeBefore, activeAfter)
	}
	read, err := boardRequest(t, registry, "reader", "subagent_read", "reader-page", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	cursor := boardPage(t, read).Cursor
	if _, err := boardRequest(t, registry, "reader", "subagent_read", "reader-ack", map[string]uint64{"cursor": cursor}); err != nil {
		t.Fatal(err)
	}
	request.Context.Messages = nil
	if err := work.DecorateBoardRequest(context.Background(), request); err != nil || len(request.Context.Messages) != 0 {
		t.Fatalf("explicit read cursor did not stop repeated notice: %#v, %v", request.Context.Messages, err)
	}
}

func TestBoardConcurrentPostsPageLimitAndTreeQuota(t *testing.T) {
	work, service, registry := newBoardTestHarness(t)
	activateBoardRun(t, service, "root")
	const posts = BoardMaxPageSize + 4
	var wg sync.WaitGroup
	errCh := make(chan error, posts)
	for i := range posts {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			requestID := fmt.Sprintf("post-%02d", i)
			arguments, _ := json.Marshal(boardPostInput{Body: fmt.Sprintf("finding %02d", i)})
			_, err := registry.Handle(context.Background(), tools.ToolRequest{ID: requestID, RequestID: requestID, IdempotencyKey: requestID, Name: "subagent_post", RunID: "root", Identity: toolsIdentity("root"), Arguments: arguments})
			if err != nil {
				errCh <- err
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if _, err := boardRequest(t, registry, "root", "subagent_read", "read-first", map[string]int{"limit": BoardMaxPageSize + 1}); err == nil {
		t.Fatal("oversized page limit was accepted")
	}
	first, err := boardRequest(t, registry, "root", "subagent_read", "read-page-1", map[string]int{"limit": BoardMaxPageSize})
	if err != nil {
		t.Fatal(err)
	}
	pageOne := boardPage(t, first)
	if len(pageOne.Messages) != BoardMaxPageSize || pageOne.Cursor != BoardMaxPageSize {
		t.Fatalf("first page = %#v", pageOne)
	}
	second, err := boardRequest(t, registry, "root", "subagent_read", "read-page-2", map[string]uint64{"cursor": pageOne.Cursor})
	if err != nil {
		t.Fatal(err)
	}
	pageTwo := boardPage(t, second)
	if len(pageTwo.Messages) != 4 || pageTwo.Cursor != posts {
		t.Fatalf("second page = %#v", pageTwo)
	}

	if _, err := boardRequest(t, registry, "root", "subagent_post", "oversize-message", boardPostInput{Body: strings.Repeat("x", BoardMaxMessageBytes+1)}); err == nil {
		t.Fatal("message byte quota was not enforced")
	}

	largeRoot := "large-page-root"
	activateBoardRun(t, service, largeRoot)
	largeState := newBoardState(largeRoot)
	for sequence := uint64(1); sequence <= 5; sequence++ {
		largeState.NextSequence = sequence
		largeState.Messages = append(largeState.Messages, BoardMessage{ID: fmt.Sprintf("%s:%d", largeRoot, sequence), Sequence: sequence, Sender: largeRoot, Kind: "finding", Body: strings.Repeat("x", BoardMaxMessageBytes)})
	}
	if err := work.Store.(versionedRecords).CAS(context.Background(), boardBucket, largeRoot, 0, largeState); err != nil {
		t.Fatal(err)
	}
	largePageResponse, err := boardRequest(t, registry, largeRoot, "subagent_read", "large-page", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	largePage := boardPage(t, largePageResponse)
	if len(largePage.Messages) == 0 || len(largePage.Messages) == 5 || len(largePageResponse.Details) > BoardMaxContextBytes {
		t.Fatalf("serialized read exceeded delivery budget: messages=%d bytes=%d", len(largePage.Messages), len(largePageResponse.Details))
	}

	quotaRoot := "quota-root"
	activateBoardRun(t, service, quotaRoot)
	state := newBoardState(quotaRoot)
	state.Messages = []BoardMessage{{ID: "seed", Sequence: 1, Sender: quotaRoot, Kind: "finding", Body: strings.Repeat("x", BoardMaxTreeBytes)}}
	var seedSize int
	for len(state.Messages[0].Body) > 0 {
		raw, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		seedSize = len(raw)
		if seedSize <= BoardMaxTreeBytes-128 {
			break
		}
		state.Messages[0].Body = state.Messages[0].Body[:len(state.Messages[0].Body)-1]
	}
	if err := work.Store.(versionedRecords).CAS(context.Background(), boardBucket, quotaRoot, 0, state); err != nil {
		t.Fatal(err)
	}
	if _, err := boardRequest(t, registry, quotaRoot, "subagent_post", "quota-post", boardPostInput{Body: "last small post"}); err == nil {
		t.Fatal("tree byte quota was not enforced")
	}
}

func TestBoardRegistrationRequiresCAS(t *testing.T) {
	work := NewWork(nonCASBoardRecords{}, 1, 1)
	work.Service = &Service{}
	if err := work.RegisterBoard(tools.NewRegistry()); err == nil || !strings.Contains(err.Error(), "versioned record store") {
		t.Fatalf("board registered without CAS: %v", err)
	}
}

func TestBoardAuditOmitsMessageContentWithoutRequestingApproval(t *testing.T) {
	ctx := context.Background()
	store, err := operasqlite.Open(ctx, filepath.Join(t.TempDir(), "audit-board.sqlite"), "audit-workspace")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	service := &Service{Records: store}
	work := NewWork(store, 1, 4)
	work.Service = service
	audit := &boardAuditCollector{}
	registry := tools.NewRegistry(tools.WithPolicy(Policy("default", audit)))
	t.Cleanup(func() { _ = registry.Close(context.Background()) })
	if err := work.RegisterBoard(registry); err != nil {
		t.Fatal(err)
	}
	activateBoardRun(t, service, "root")
	response, err := boardRequest(t, registry, "root", "subagent_post", "audit-post", boardPostInput{Body: "secret=do-not-log"})
	if err != nil {
		t.Fatalf("board post unexpectedly required approval: %v", err)
	}
	if boardReceipt(t, response).Sequence != 1 {
		t.Fatalf("board post returned an invalid receipt: %#v", response)
	}
	events := audit.snapshot()
	if len(events) != 1 || len(events[0].Arguments) != 0 || events[0].ArgumentsHash == "" {
		t.Fatalf("board audit should contain metadata and a hash only: %#v", events)
	}
}

func TestSanitizeBoardTextRedactsQuotedCredentialKeys(t *testing.T) {
	input := `{"password":"password-secret","token":"token-secret","secret":"secret-secret","api_key":"api-key-secret","access_token":"access-token-secret","refresh_token":"refresh-token-secret","authorization":"Bearer authorization-secret","client_secret":"client-secret-value","private_key":"private-key-value","credential":"credential-value","cookie":"cookie-value"}`
	redacted := sanitizeBoardText(input)
	for _, secret := range []string{
		"password-secret",
		"token-secret",
		"secret-secret",
		"api-key-secret",
		"access-token-secret",
		"refresh-token-secret",
		"authorization-secret",
		"client-secret-value",
		"private-key-value",
		"credential-value",
		"cookie-value",
	} {
		if strings.Contains(redacted, secret) {
			t.Errorf("sanitized board text retained credential value %q: %s", secret, redacted)
		}
	}
	if !strings.Contains(redacted, "[REDACTED]") {
		t.Fatalf("credential values were not replaced: %s", redacted)
	}
}

func TestBoardToolsAreNotSpawnCapability(t *testing.T) {
	work, service, _ := newBoardTestHarness(t)
	activateBoardRun(t, service, "root")
	if err := work.Store.Put(context.Background(), delegationPlanKind, "root", DelegationPlan{Nodes: []DelegationNode{{ID: "parent-work", Owner: "parent", State: "running", ReadScope: []string{"allowed"}}}}); err != nil {
		t.Fatal(err)
	}
	guard := &Guard{}
	guard.Work = work
	guard.SetMode("root", RuntimeMode{Name: "restricted", Tools: ToolAccess{AllowDelegation: false}})
	for _, name := range []string{"subagent_post", "subagent_read"} {
		called := false
		_, err := guard.Middleware(context.Background(), tools.ToolRequest{RunID: "root", Name: name}, tools.ToolDescriptor{Name: name}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
			called = true
			return tools.ToolResponse{}, nil
		})
		if err != nil || !called {
			t.Fatalf("board tool %q was tied to spawn permission: called=%v err=%v", name, called, err)
		}
	}
	called := false
	_, err := guard.Middleware(context.Background(), tools.ToolRequest{RunID: "root", Name: "subagent_spawn"}, tools.ToolDescriptor{Name: "subagent_spawn"}, func(context.Context, tools.ToolRequest) (tools.ToolResponse, error) {
		called = true
		return tools.ToolResponse{}, nil
	})
	if err == nil || called {
		t.Fatalf("spawn was allowed while delegation is off: called=%v err=%v", called, err)
	}
}

func TestBoardHistorySurvivesSQLiteRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "durable-board.sqlite")
	store, err := operasqlite.Open(ctx, path, "restart-workspace")
	if err != nil {
		t.Fatal(err)
	}
	service := &Service{Records: store}
	work := NewWork(store, 2, 8)
	work.Service = service
	service.Work = work
	registry := tools.NewRegistry(tools.WithPolicy(Policy("default")))
	if err := work.RegisterBoard(registry); err != nil {
		t.Fatal(err)
	}
	activateBoardRun(t, service, "root")
	child := activateBoardChild(t, work, service, "root", "worker")
	if _, err := boardRequest(t, registry, "worker", "subagent_post", "durable-post", boardPostInput{Body: "recover this decision", Kind: "decision"}); err != nil {
		t.Fatal(err)
	}
	if err := registry.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := operasqlite.Open(ctx, path, "restart-workspace")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	serviceAfterRestart := &Service{Records: reopened}
	workAfterRestart := NewWork(reopened, 2, 8)
	workAfterRestart.Service = serviceAfterRestart
	serviceAfterRestart.Work = workAfterRestart
	storedChild, err := workAfterRestart.child(ctx, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	workAfterRestart.setActiveClaim(storedChild)
	activateBoardRun(t, serviceAfterRestart, "root")
	activateBoardRun(t, serviceAfterRestart, "worker")
	registryAfterRestart := tools.NewRegistry(tools.WithPolicy(Policy("default")))
	if err := workAfterRestart.RegisterBoard(registryAfterRestart); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = registryAfterRestart.Close(context.Background()) })
	response, err := boardRequest(t, registryAfterRestart, "root", "subagent_read", "read-after-restart", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	page := boardPage(t, response)
	if len(page.Messages) != 1 || page.Messages[0].Body != "recover this decision" || page.Messages[0].Sender != "worker" {
		t.Fatalf("durable history was not recovered: %#v", page)
	}
	workerResponse, err := boardRequest(t, registryAfterRestart, "worker", "subagent_read", "worker-read-after-restart", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	workerPage := boardPage(t, workerResponse)
	if len(workerPage.Messages) != 1 || workerPage.Messages[0].ID != page.Messages[0].ID {
		t.Fatalf("offline child did not recover its unread message: %#v", workerPage)
	}
}

type nonCASBoardRecords struct{}

func (nonCASBoardRecords) Get(context.Context, string, string) (records.Document, error) {
	return records.Document{}, errors.New("unused")
}
func (nonCASBoardRecords) List(context.Context, string) ([]records.Document, error) {
	return nil, nil
}
func (nonCASBoardRecords) Put(context.Context, string, string, any) error { return nil }

type boardAuditCollector struct {
	mu     sync.Mutex
	events []policy.AuditEvent
}

func (c *boardAuditCollector) Append(_ context.Context, event policy.AuditEvent) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, event)
	return nil
}

func (c *boardAuditCollector) snapshot() []policy.AuditEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]policy.AuditEvent(nil), c.events...)
}

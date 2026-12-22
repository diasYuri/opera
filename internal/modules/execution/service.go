package execution

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/diasYuri/opera/internal/modules/context"
	"github.com/diasYuri/opera/internal/modules/skills/catalog"
	"github.com/diasYuri/opera/internal/modules/summarizer"
	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/agent/compaction"
	"github.com/diasYuri/y/pkg/ai"
	"github.com/diasYuri/y/pkg/policy"
)

const HarnessVersion = "opera-f1-y1.3.1"

const UnlimitedMaxTurns = math.MaxInt32

type Service struct {
	AuditInventory                          func(context.Context, string) ([]AuditFile, error)
	UntrackedInventory                      func(context.Context, string) ([]string, error)
	InvestigationInventory                  func(context.Context, string) ([]string, error)
	InvestigationGit                        func(context.Context, string, []string) (string, error)
	InvestigationExclusion                  func(context.Context, string, string) (string, error)
	AuditRead                               func(context.Context, string, string, int64, int) (AuditChunk, error)
	ReadApprovalFile                        ApprovalFileReader
	ResponseFormat                          *ai.ResponseFormat
	controlMu                               sync.Mutex
	ToolGenerationSource                    func() string
	WorkToolGenerationSource                func() string
	LegacyToolGenerationSource              func() string
	WithoutContextGenerationSource          func() string
	PreDelegationGenerationSource           func() string
	PreTakeoverGenerationSource             func() string
	PreContextReadGenerationSource          func() string
	PreOptionalPlanGenerationSource         func() string
	PreRetryGenerationSource                func() string
	PreCloseGenerationSource                func() string
	PreGitReadGenerationSource              func() string
	PreAlternativeGroupGenerationSource     func() string
	PreAlternativeGroupWorkGenerationSource func() string
	PreSubagentSchemasGenerationSource      func() string
	PreWorkCriteriaGenerationSource         func() string
	cursorKeyOnce                           sync.Once
	cursorKey                               []byte
	cursorKeyErr                            error
	reconfiguring                           bool
	Records                                 Records
	Work                                    *Work
	QuestionBroker                          *QuestionBroker
	Summarizer                              compaction.Summarizer
	SessionMemory                           *summarizer.Memory
	ContextArchive                          *ContextArchive
	ModelInfo                               ai.Model
	SummaryTimeout                          time.Duration
	WaitForContext                          bool
	Backstage                               *Backstage
	ContextBudget                           int
	activeMu                                sync.Mutex
	active                                  map[string]activeOperation
	activeWG                                sync.WaitGroup
	closed                                  bool
	observers                               context.Context
	stopObservers                           context.CancelFunc
	Runner                                  Runner
	Orchestrators                           map[OrchestrationProfile]RuntimeModeOrchestrator
	Store                                   ExecutionStore
	Guard                                   *Guard
	Workspace, Provider, Model, Mode        string
	MaxTokens                               int
	ContextLimitDefault                     bool
	ContextPaths                            []string
	ContextPathSource                       ContextPathReader
	LoadImages                              func(context.Context, []string) ([]ai.ContentBlock, error)
	LoadContext                             func(context.Context, string, []string, int) (contextdata.Bundle, error)
	ContextSummary                          []contextdata.Source
	Skills                                  RunSkills
	headroomMu                              sync.Mutex
	runHeadroom                             map[string]int64
	runWarningKey                           map[string]string
}

func (s *Service) contextReadCursorKey() ([]byte, error) {
	s.cursorKeyOnce.Do(func() {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			s.cursorKeyErr = err
			return
		}
		s.cursorKey = key
	})
	return s.cursorKey, s.cursorKeyErr
}

type ContextPathReader interface{ Current() []string }

// RunSkills is the application-facing skill projection and run-lifecycle port.
type RunSkills interface {
	Refresh() skillcatalog.Catalog
	Catalog() skillcatalog.Catalog
	PinRun(string) skillcatalog.Catalog
	ReleaseRun(string)
	CatalogFor(string) skillcatalog.Catalog
	SystemPromptFor(string) string
	ExplicitNames(string, string) []string
	InstructionsForNames(string, []string) string
}

func (s *Service) Metadata(ctx context.Context, id string) (Metadata, error) {
	raw, err := s.Store.GetMetadata(ctx, "run:"+id)
	if err != nil {
		return Metadata{}, delegationPersistenceError("load run metadata", err)
	}
	var value Metadata
	err = json.Unmarshal(raw, &value)
	return value, delegationPersistenceError("decode run metadata", err)
}
func (s *Service) saveMetadata(ctx context.Context, id string, value Metadata) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return delegationPersistenceError("save run metadata", s.Store.PutMetadata(ctx, "run:"+id, raw))
}

func (s *Service) Execute(ctx context.Context, request Request, emit func(Event) error) (Result, error) {
	var deliver func(context.Context, Event) error
	if emit != nil {
		deliver = func(_ context.Context, event Event) error { return emit(event) }
	}
	return s.executeWithClaim(ctx, request, deliver)
}

func (s *Service) executeWithClaim(ctx context.Context, request Request, deliver func(context.Context, Event) error) (Result, error) {
	var claim Child
	if s.Work != nil && request.ID != "" {
		if request.childAttempt == 0 {
			if child, err := s.Work.child(ctx, request.ID); err == nil && child.ParentID != "" {
				release, locked, lockErr := s.Work.tryChildProcessLock(ctx, child.ID)
				if lockErr != nil {
					return Result{ID: request.ID, ExitCode: 1}, childSupervisionError("acquire child process lock", lockErr)
				}
				if !locked && s.Work.hasChildProcessLocker() {
					return Result{ID: request.ID, ExitCode: 1}, ErrChildOwned
				}
				if release != nil {
					defer release()
				}
				claimed, claimErr := s.Work.claimChild(ctx, child.ID)
				if claimErr != nil {
					return Result{ID: request.ID, ExitCode: 1}, childSupervisionError("claim child execution", claimErr)
				}
				request.childAttempt = claimed.attempt
				request.childOwner = claimed.owner
			} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return Result{ID: request.ID, ExitCode: 1}, childSupervisionError("load child execution", err)
			}
		}
		if request.childAttempt != 0 {
			child, err := s.Work.child(ctx, request.ID)
			if err != nil {
				return Result{ID: request.ID, ExitCode: 1}, childSupervisionError("load claimed child execution", err)
			}
			if child.Status != ChildRunning || child.attempt != request.childAttempt || child.owner != request.childOwner || request.childOwner == "" {
				return Result{ID: request.ID, ExitCode: 1}, ErrChildOwned
			}
			claim = child
			if request.skillPrompt == "" {
				request.skillPrompt = child.skillPrompt
			}
			s.Work.setActiveClaim(claim)
		}
	}
	result, runErr := s.executeForeground(ctx, request, deliver)
	if claim.ID != "" {
		finishErr := s.Work.finishClaim(claim, result, runErr)
		s.Work.clearActiveClaim(claim.ID, claim.attempt, claim.owner)
		if finishErr != nil {
			result.ExitCode = 1
			return result, childSupervisionError("finalize child execution", finishErr)
		}
	}
	return result, runErr
}

func childSupervisionError(operation string, err error) error {
	if errors.Is(err, ErrChildOwned) || errors.Is(err, ErrChildrenPending) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, agent.ErrOperationInDoubt) {
		return err
	}
	return executionInfrastructureError(operation, err)
}

func (s *Service) executeForeground(ctx context.Context, request Request, emit func(context.Context, Event) error) (Result, error) {
	if request.Approve != "" && request.Deny != "" {
		return Result{ExitCode: 2}, errors.New("choose either approve or deny")
	}
	id := request.ID
	if id == "" {
		id = rand.Text()
	}
	ctx, cancel, observation, err := s.beginRun(ctx, id)
	if err != nil {
		return Result{ID: id, SessionID: request.SessionID, ExitCode: 1}, err
	}
	defer cancel()
	defer s.unregister(id, nil)
	var deliver func(Event) error
	if emit != nil {
		deliver = func(event Event) error { return emit(ctx, event) }
	}
	return s.executeRun(ctx, cancel, id, request, observation, deliver, nil)
}

// beginRun admits product work before it starts using the runner or stores.
func (s *Service) beginRun(scope context.Context, id string) (context.Context, context.CancelFunc, *contextObservation, error) {
	ctx, cancel := context.WithCancel(scope)
	observation := new(contextObservation)
	if s.Backstage != nil {
		ctx = context.WithValue(ctx, contextObservationKey{}, observation)
	}
	if err := s.register(id, cancel, ctx, ""); err != nil {
		cancel()
		return nil, nil, nil, err
	}
	return ctx, cancel, observation, nil
}

func (s *Service) executeRun(ctx context.Context, cancel context.CancelFunc, id string, request Request, observation *contextObservation, emit func(Event) error, managed *ManagedRun) (result Result, runErr error) {
	result = Result{ID: id, SessionID: request.SessionID}
	defer func() {
		s.clearRunHeadroom(id)
		if s.Backstage != nil && (runErr != nil || result.ExitCode != 0 || ctx.Err() != nil) {
			s.Backstage.cancelRun(id)
		}
	}()
	if s.Skills != nil {
		s.Skills.PinRun(id)
		defer s.Skills.ReleaseRun(id)
	}
	state, metadata, initial, err := s.prepare(ctx, id, request)
	if err != nil {
		result.ExitCode = 1
		return result, err
	}
	mode, profile, strategy, err := s.resolveStrategy(request, metadata)
	if err != nil {
		result.ExitCode = 2
		return result, err
	}
	delegationMode, err := s.activeDelegationMode(ctx, id, metadata, mode, profile)
	if err != nil {
		result.ExitCode = 1
		return result, err
	}
	if s.Guard == nil && (requiresCapabilityGuard(mode.Tools) || requiresCapabilityGuard(profile.Tools)) {
		result.ExitCode = 1
		return result, errors.New("runtime mode or agent profile requires the execution capability guard")
	}
	request.RuntimeMode = mode.ID
	request.AgentProfile = profile.ID
	metadata.RuntimeMode = mode.ID
	metadata.RuntimeModeDigest = mode.Digest()
	metadata.AgentProfile = profile.ID
	metadata.ProfileDigest = profile.Digest()
	if s.Guard != nil {
		s.Guard.SetMode(id, mode)
		defer s.Guard.ClearMode(id)
		s.Guard.SetDelegationMode(id, delegationMode)
		defer s.Guard.ClearDelegationMode(id)
		if request.ID != "" && !request.newRun {
			isPreRead := s.preContextRead(metadata.ToolGeneration)
			s.Guard.SetLegacyContext(id, metadata.ToolGeneration != s.toolGenerationFor(metadata.WorkContract) && !s.preDelegation(metadata.ToolGeneration) && !s.preTakeover(metadata.ToolGeneration) && !s.preOptionalPlan(metadata.ToolGeneration) && !s.preRetry(metadata.ToolGeneration) && !s.preClose(metadata.ToolGeneration) && !s.preGitRead(metadata.ToolGeneration) && !s.preAlternativeGroup(metadata.ToolGeneration) && !s.preWorkCriteria(metadata.ToolGeneration) && !isPreRead)
			defer s.Guard.SetLegacyContext(id, false)
			s.Guard.SetLegacyContextRead(id, isPreRead)
			defer s.Guard.SetLegacyContextRead(id, false)
			s.Guard.SetLegacyGitRead(id, metadata.ToolGeneration != "" && s.toolGeneration() != "" && metadata.ToolGeneration != s.toolGenerationFor(metadata.WorkContract) && !s.withoutContext(metadata.ToolGeneration) && !s.preAlternativeGroup(metadata.ToolGeneration) && !s.preWorkCriteria(metadata.ToolGeneration))
			defer s.Guard.SetLegacyGitRead(id, false)
		}
		s.Guard.SetProfile(id, profile)
		defer s.Guard.ClearProfile(id)
		if metadata.ParentID != "" && request.ContextReadGrant != nil {
			s.Guard.SetContextReadGrant(id, *request.ContextReadGrant)
			defer s.Guard.ClearContextReadGrant(id)
		}
	}
	if request.ID != "" && !request.newRun && request.Prompt != "" && state.Status == agent.RunCompleted {
		return Result{ID: id, ExitCode: 2}, errors.New("completed execution is immutable; use run --continue to add a new message")
	}
	result.SessionID = metadata.SessionID
	if managed != nil {
		unsubscribe, err := managed.trackEvents(ctx, request.ID != "" && !request.newRun)
		if err != nil {
			result.ExitCode = 1
			return result, err
		}
		defer unsubscribe()
	}
	paths := s.currentContextPaths()
	if len(paths) == 0 {
		paths = metadata.ContextPaths
	}
	if request.Prompt == "" && len(state.Agent.Transcript) == 0 {
		request.Prompt = metadata.InitialPrompt
	}
	ops, err := s.checkRunRecovery(ctx, state.Version, &result)
	if err != nil {
		return result, err
	}
	if s.Work != nil {
		if request.ID != "" && !request.newRun {
			if outcome, stop, err := s.recoverChildRuns(ctx, id, &request, result); stop {
				return outcome, err
			}
		}
		if err := s.index(ctx, id, metadata, Result{State: "running", Checkpoint: state.Version}); err != nil {
			result.ExitCode = 1
			return result, executionInfrastructureError("index running execution", err)
		}
		defer func() { s.Work.CancelParent(id) }()
	}

	if state.Status == agent.RunRecoverable || state.Agent.PendingApproval != nil {
		repairTranscript(&state, ops)
	}
	resolution, approval, stop, err := s.authorizeResume(ctx, request, state, metadata, &result)
	if stop {
		return result, err
	}
	if approval != nil {
		s.Guard.Set(id, approval)
		defer s.Guard.Set(id, nil)
	}
	streamError, unsubscribe := s.foregroundEvents(ctx, cancel, id, metadata.SessionID, emit)
	defer unsubscribe()
	run, code, err := s.buildRunRequest(ctx, id, request, metadata, state, initial, mode, profile, paths, delegationMode, resolution)
	if err != nil {
		result.ExitCode = code
		return result, err
	}
	if request.InteractiveQuestions {
		ctx = context.WithValue(ctx, questionRunKey{}, id)
	}
	if metadata.WorkContract != "" {
		if metadata.ParentID == "" && request.ID != "" && !request.newRun && state.Version > 0 && request.Prompt != "" && request.Prompt != metadata.InitialPrompt {
			if err := s.Work.recordWorkInstruction(ctx, id, state.Version, request.Prompt); err != nil {
				return Result{ID: id, ExitCode: 1}, executionInfrastructureError("record resumed work instruction", err)
			}
		}
		ctx = withWorkProgressFloor(ctx, ops)
	}
	response, runErr := strategy.Run(ctx, s.Runner, run)
	return s.finalizeRun(ctx, result, metadata, state.Version, response, runErr, observation, streamError)
}

func (s *Service) buildRunRequest(ctx context.Context, id string, request Request, metadata Metadata, state agent.Snapshot, initial bool, mode RuntimeMode, profile AgentProfile, paths []string, delegationMode delegationAccess, resolution *policy.ApprovalResolution) (agent.RunRequest, int, error) {
	if (metadata.WorkContract == investigationContractV1 || metadata.WorkContract == broadInvestigationContractV1) && s.Work != nil && mode.Tools.AllowTaskManagement && profile.Tools.AllowTaskManagement {
		if err := s.Work.ensureInvestigationTask(ctx, id, metadata.InitialPrompt); err != nil {
			return agent.RunRequest{}, 1, err
		}
	}
	if metadata.WorkContract == auditContractV1 {
		if err := s.refreshAudit(ctx, id); err != nil {
			return agent.RunRequest{}, 1, err
		}
	}
	if metadata.Worker && s.Work != nil {
		if err := s.Work.EnsurePlan(ctx, id, metadata.InitialPrompt); err != nil {
			return agent.RunRequest{}, 1, err
		}
	}
	if s.LoadContext == nil {
		return agent.RunRequest{}, 0, errors.New("context loader is unavailable")
	}
	bundle, contextErr := s.LoadContext(ctx, s.Workspace, paths, s.ContextBudget)
	if contextErr != nil {
		return agent.RunRequest{}, 2, contextErr
	}
	var skillCatalog, skillInstructions string
	if s.Skills != nil {
		skillCatalog = s.Skills.SystemPromptFor(id)
		activations := append([]string(nil), metadata.SkillActivations...)
		activations = append(activations, s.Skills.ExplicitNames(id, request.skillActivationText(metadata))...)
		skillInstructions = s.Skills.InstructionsForNames(id, activations)
	}
	sessionContext := s.sessionContextPromptFor(id, mode, profile)
	sessionContext.AllowNoteTool = false
	sessionContext.AllowReadTool = false
	var childTaskID string
	if metadata.ParentID != "" {
		childTaskID = metadata.TaskID
	}
	hasOpenTasks := false
	if metadata.ParentID == "" && s.Work != nil && toolAllowed(mode.Tools, "task_list") && toolAllowed(profile.Tools, "task_list") {
		var err error
		hasOpenTasks, err = s.Work.hasOpenTasks(ctx, id)
		if err != nil {
			return agent.RunRequest{}, 1, fmt.Errorf("inspect active task plan: %w", err)
		}
	}
	builtPrompt := BuildPrompt(PromptInput{
		WorkspaceRoot:     s.Workspace,
		Environment:       s.collectPromptEnvironment(),
		RuntimeMode:       mode,
		AgentProfile:      profile,
		WorkspaceContext:  bundle.Text,
		SkillCatalog:      skillCatalog,
		SkillInstructions: skillInstructions,
		DelegationMode:    delegationMode,
		WorkContract:      metadata.WorkContract,
		IndependentReview: metadata.IndependentReview,
		SessionContext:    sessionContext,
		HasOpenTasks:      hasOpenTasks,
		Worker:            metadata.Worker && s.Work != nil,
		Child:             metadata.ParentID != "",
		ChildTaskID:       childTaskID,
		Task:              request.Prompt,
	})
	if s.SessionMemory != nil {
		owner, err := s.contextOwner(ctx, metadata)
		if err != nil {
			return agent.RunRequest{}, 1, err
		}
		s.materializeContext(ctx, owner.SessionID)
	}
	modePrompt := builtPrompt.UserPrompt
	run := agent.RunRequest{RunID: id, SessionID: metadata.SessionID, WorkspaceID: s.Workspace, WorkspaceRoot: s.Workspace, Identity: policy.Identity{CallerID: "opera", WorkspaceID: s.Workspace, SessionID: metadata.SessionID}, Model: ai.Model{ID: s.Model, Provider: ai.ProviderID(s.Provider)}, Prompt: modePrompt, Approval: resolution, PolicyVersion: "opera:" + s.Mode, SystemPrompt: builtPrompt.SystemPrompt}
	if len(request.ImagePaths) > 0 {
		if s.LoadImages == nil {
			return agent.RunRequest{}, 0, errors.New("image input is unavailable")
		}
		_, imageErr := s.LoadImages(ctx, request.ImagePaths)
		if imageErr != nil {
			return agent.RunRequest{}, 0, imageErr
		}
		content := []ai.ContentBlock{{Type: ai.ContentText, Text: modePrompt}}
		for _, path := range request.ImagePaths {
			content = append(content, contextdata.ImageReference(path))
		}
		msg := ai.Message{Role: ai.RoleUser, Content: content}
		if metadata.ParentID != "" {
			msg = summarizer.TagMessageDetails(msg, summarizer.OriginEnvelope{
				Origin:  summarizer.OriginChildAssignment,
				Version: 1,
				Kind:    "child_assignment",
			})
		}
		run.Prompt = ""
		run.Messages = []ai.Message{msg}
	}
	if initial {
		state.Agent.ToolTimeout = 0
		state.Agent.MaxTurns = UnlimitedMaxTurns
		run.InitialState = &state
	}
	// An explicit retry already has its unanswered user message in the
	// checkpoint. Sending that same prompt again would duplicate history.
	if request.ID != "" && !request.newRun && len(state.Agent.Transcript) > 0 {
		last := state.Agent.Transcript[len(state.Agent.Transcript)-1]
		if last.Role == ai.RoleUser {
			var text string
			for _, block := range last.Content {
				if block.Type == ai.ContentText {
					text += block.Text
				}
			}
			// Earlier worker runs prefixed the task-management instructions in
			// the user message. Match that history as well as new prompts.
			const legacyWorkerPrefix = "Plan this task with task_create/task_refine before changing files. Use local subagents when useful; verify their results and complete the plan.\nTask: "
			if text == modePrompt || (metadata.Worker && text == mode.PromptPrefix+profile.PromptPrefix+legacyWorkerPrefix+request.Prompt) {
				run.Prompt = ""
			}
		}
	}
	// Tag all child assignment prompts explicitly so downstream hooks (/context
	// image hydration, memory consent) never mistake them for verifiable human prompts.
	if metadata.ParentID != "" && len(run.Messages) == 0 && run.Prompt != "" {
		msg := summarizer.TagMessageDetails(
			ai.Message{
				Role:    ai.RoleUser,
				Content: []ai.ContentBlock{{Type: ai.ContentText, Text: run.Prompt}},
			},
			summarizer.OriginEnvelope{
				Origin:  summarizer.OriginChildAssignment,
				Version: 1,
				Kind:    "child_assignment",
			},
		)
		run.Prompt = ""
		run.Messages = []ai.Message{msg}
	}
	return run, 0, nil
}

func (s *Service) sessionContextPromptFor(runID string, mode RuntimeMode, profile AgentProfile) SessionContextPrompt {
	if s.ContextArchive == nil && s.SessionMemory == nil {
		return SessionContextPrompt{}
	}
	prompt := SessionContextPrompt{Enabled: true}
	if s.SessionMemory != nil {
		allowNote := toolAllowed(mode.Tools, SessionContextNote) && toolAllowed(profile.Tools, SessionContextNote)
		if s.Guard != nil {
			allowNote = allowNote && s.Guard.IsContextNoteAllowed(runID)
		}
		prompt.AllowNoteTool = allowNote
	}
	if s.ContextArchive != nil {
		allowRead := toolAllowed(mode.Tools, SessionContextReadToolName) && toolAllowed(profile.Tools, SessionContextReadToolName)
		if s.Guard != nil {
			allowRead = allowRead && s.Guard.IsContextReadAllowed(runID)
		}
		prompt.AllowReadTool = allowRead
	}
	return prompt
}

func (s *Service) collectPromptEnvironment() PromptEnvironment {
	model := strings.TrimSpace(s.Model)
	if model == "" {
		model = strings.TrimSpace(s.ModelInfo.ID)
	}
	provider := strings.TrimSpace(s.Provider)
	if provider == "" {
		provider = strings.TrimSpace(string(s.ModelInfo.Provider))
	}
	env := PromptEnvironment{
		WorkspaceRoot: s.Workspace,
		Platform:      runtime.GOOS + "/" + runtime.GOARCH,
		Shell:         detectShellName(),
		Model:         model,
		Provider:      provider,
	}
	if strings.TrimSpace(s.Workspace) != "" {
		isGit := isGitWorkspace(s.Workspace)
		env.IsGitRepo = &isGit
	}
	return env
}

func isGitWorkspace(dir string) bool {
	current := filepath.Clean(strings.TrimSpace(dir))
	if current == "" || current == "." {
		return false
	}
	for {
		if _, err := os.Stat(filepath.Join(current, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(current)
		if parent == current {
			return false
		}
		current = parent
	}
}

func detectShellName() string {
	shell := strings.TrimSpace(os.Getenv("SHELL"))
	if shell == "" && runtime.GOOS == "windows" {
		shell = strings.TrimSpace(os.Getenv("COMSPEC"))
	}
	if shell == "" {
		return ""
	}
	return filepath.Base(shell)
}

func (s *Service) finalizeRun(ctx context.Context, result Result, metadata Metadata, priorVersion uint64, response agent.RunResponse, runErr error, observation *contextObservation, streamError func() error) (Result, error) {
	id := result.ID
	result.Checkpoint = response.Snapshot.Version
	result.State = string(response.Snapshot.Status)
	result.Text = lastText(response.Result.Messages)
	for i := len(response.Result.Messages) - 1; i >= 0; i-- {
		if response.Result.Messages[i].Role == ai.RoleUser {
			break
		}
		if response.Result.Messages[i].Role == ai.RoleAssistant {
			result.StructuredOutput = append(json.RawMessage(nil), response.Result.Messages[i].StructuredOutput...)
			break
		}
	}
	if errors.Is(runErr, ErrChildrenPending) {
		result.State = "waiting_children"
		result.ExitCode = 3
		runErr = nil
		children, e := s.Work.approvalChildren(ctx, id)
		if e != nil {
			return Result{ID: id, ExitCode: 1}, executionInfrastructureError("load children for pending completion", e)
		}
		for _, child := range children {
			if child.Outcome.Approval != nil {
				result.Approval = child.Outcome.Approval
				break
			}
		}
	} else if errors.Is(runErr, agent.ErrApprovalPending) {
		view, err := approvalFor(ctx, s.Workspace, s.Mode, response.Snapshot.Agent.PendingApproval, s.ReadApprovalFile)
		if err != nil {
			result.ExitCode = 1
			return result, err
		}
		if view != nil {
			view.Agent = id
			view.TaskID = metadata.TaskID
		}
		metadata.Pending = view
		result.Approval = view
		result.ExitCode = 3
		runErr = nil
	} else if errors.Is(runErr, agent.ErrOperationInDoubt) {
		result.ExitCode = 4
	} else if errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) {
		result.ExitCode = 130
	} else if errors.Is(runErr, errWorkIncomplete) {
		result.State = "recoverable"
		result.ExitCode = 1
	} else if runErr != nil {
		result.ExitCode = 1
	} else {
		metadata.Pending = nil
	}
	cleanupCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer done()
	if metadata.WorkContract != "" {
		completion, err := s.workCompletion(cleanupCtx, id, metadata)
		if err != nil {
			return Result{ID: id, ExitCode: 1}, executionInfrastructureError("inspect work completion", err)
		}
		result.Completion = completion
		if runErr == nil && completion != nil {
			target := workCriterionByID(completion, investigationTarget)
			if completion.Contract == broadInvestigationContractV1 && completion.Located == nil && target != nil && target.Partial {
				if result.Text != "" {
					result.Text += "\n\n"
				}
				result.Text += "Inconclusive: no target was confirmed; this does not prove absence."
			}
			if len(completion.CoverageExclusions) > 0 {
				if result.Text != "" {
					result.Text += "\n\n"
				}
				result.Text += "Partial workspace coverage; excluded paths:"
				for _, exclusion := range completion.CoverageExclusions {
					result.Text += fmt.Sprintf("\n- %q: %s", exclusion.Path, exclusion.Reason)
				}
			}
		}
	}
	if err := s.saveMetadata(cleanupCtx, id, metadata); err != nil {
		return Result{ID: id, ExitCode: 1}, executionInfrastructureError("persist final execution metadata", err)
	}
	streamErr := streamError()
	expectedCancellation := errors.Is(streamErr, context.Canceled) && errors.Is(runErr, context.Canceled)
	if streamErr != nil && !expectedCancellation {
		return Result{ID: id, ExitCode: 1}, streamErr
	}
	if err := s.Boundary(cleanupCtx, id); err != nil {
		return Result{ID: id, ExitCode: 1}, executionInfrastructureError("persist final execution boundary", err)
	}
	if err := s.index(cleanupCtx, id, metadata, result); err != nil {
		return Result{ID: id, ExitCode: 1}, executionInfrastructureError("index final execution", err)
	}
	completed := runErr == nil && result.ExitCode == 0 && response.Snapshot.Status == agent.RunCompleted
	if completed && s.SessionMemory != nil && metadata.ParentID == "" {
		if err := s.useCompletedHead(cleanupCtx, id, metadata); err != nil && !errors.Is(err, errContextLineage) {
			warnContext(cleanupCtx, "update session head for Backstage", "run_id", id)
		}
	}
	done()
	if completed && response.Snapshot.Version != priorVersion {
		s.finishContext(ctx, id, metadata, response.Snapshot.Agent.Transcript, *observation)
	}

	return result, runErr
}

func requiresCapabilityGuard(access ToolAccess) bool {
	return len(access.AllowedTools) > 0 || len(access.DeniedTools) > 0 || !access.AllowMutations || !access.AllowDelegation || !access.AllowTaskManagement
}

func lastText(messages []ai.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == ai.RoleUser {
			return ""
		}
		if messages[i].Role == ai.RoleAssistant {
			var text string
			for _, block := range messages[i].Content {
				if block.Type == ai.ContentText {
					text += block.Text
				}
			}
			return text
		}
	}
	return ""
}

func (s *Service) currentContextPaths() []string {
	if s.ContextPathSource != nil {
		return s.ContextPathSource.Current()
	}
	return append([]string(nil), s.ContextPaths...)
}

func (s *Service) toolGenerationFor(contract string) string {
	if contract != "" && s.WorkToolGenerationSource != nil {
		return s.WorkToolGenerationSource()
	}
	return s.toolGeneration()
}

func (s *Service) toolGeneration() string {
	if s.ToolGenerationSource == nil {
		return ""
	}
	return s.ToolGenerationSource()
}

func (s *Service) setRunHeadroom(runID string, tokens int64) {
	if s == nil || runID == "" {
		return
	}
	s.headroomMu.Lock()
	defer s.headroomMu.Unlock()
	if s.runHeadroom == nil {
		s.runHeadroom = make(map[string]int64)
	}
	s.runHeadroom[runID] = tokens
}

func (s *Service) runHeadroomValue(runID string) (int64, bool) {
	if s == nil || runID == "" {
		return 0, false
	}
	s.headroomMu.Lock()
	defer s.headroomMu.Unlock()
	v, ok := s.runHeadroom[runID]
	return v, ok
}

func (s *Service) clearRunHeadroom(runID string) {
	if s == nil || runID == "" {
		return
	}
	s.headroomMu.Lock()
	defer s.headroomMu.Unlock()
	delete(s.runHeadroom, runID)
	delete(s.runWarningKey, runID)
}

func (s *Service) clearRunContextWarning(runID string) {
	if s == nil || runID == "" {
		return
	}
	s.headroomMu.Lock()
	defer s.headroomMu.Unlock()
	delete(s.runWarningKey, runID)
}

// effectiveConfiguredLimit returns the user-configured context cap, or 0 when
// limits.context_tokens is still at its default and the model's real context
// window is known (allowing the model's real window to govern without being
// artificially capped by the fallback default).
func (s *Service) effectiveConfiguredLimit(model ai.Model) int64 {
	if s == nil {
		return 0
	}
	return s.configuredLimitFor(model, s.MaxTokens)
}

func (s *Service) configuredLimitFor(model ai.Model, configured int) int64 {
	if s != nil && s.ContextLimitDefault && model.ContextWindow > 0 && (configured <= 0 || configured == s.MaxTokens) {
		return 0
	}
	if configured > 0 {
		return int64(configured)
	}
	if s != nil {
		return int64(s.MaxTokens)
	}
	return 0
}

func isNonBlockingDegradationWarning(code string) bool {
	return code == ContextWarningCodeTailReduced || code == ContextWarningCodeEmergencyArchive
}

// emitRunContextWarning enforces child-run visibility policy and per-run
// deduplication before delivering a ContextWarning to the interactive owner:
//   - Non-blocking child degradations (tail_reduced / emergency_archive) are
//     suppressed so parallel subagents do not pollute the foreground status.
//   - Blocking/failure child warnings (window_blocked / summarizer_failed / etc.)
//     are emitted with explicit child_run_id attribution.
//   - Identical repeated warnings for the same run and prefix boundary are
//     suppressed until the boundary, limit, or code changes.
func (s *Service) emitRunContextWarning(ctx context.Context, runID string, isChild bool, warn ContextWarning, prefixCount int) {
	if isChild {
		if isNonBlockingDegradationWarning(warn.Code) {
			return
		}
		if runID != "" {
			warn.Key = "child_run_id"
			warn.ID = runID
		}
	}
	if s != nil && runID != "" {
		dedupKey := warn.Code + "|" + warn.Reason + "|" + int64Key(warn.InputLimit) + "|" + int64Key(int64(prefixCount))
		s.headroomMu.Lock()
		if s.runWarningKey == nil {
			s.runWarningKey = make(map[string]string)
		}
		if s.runWarningKey[runID] == dedupKey {
			s.headroomMu.Unlock()
			return
		}
		s.runWarningKey[runID] = dedupKey
		s.headroomMu.Unlock()
	}
	emitContextWarning(ctx, warn)
}

func int64Key(v int64) string {
	if v == 0 {
		return "0"
	}
	var buf [24]byte
	i := len(buf)
	neg := v < 0
	if neg {
		v = -v
	}
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

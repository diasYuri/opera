# 08 · Migrar compactação manual e branches

Status: done

Dependências — 07

[Contrato e critérios comuns](../spec.md)

## Trabalho

Mover Compact e ForkSummary para jobs explícitos. Versionar journal e representação do checkpoint, aceitar marcador com cauda, retomar operações antigas e adotar contexto legado sem misturar linhagens. Ajustar contratos de CLI e chat e garantir composição correta para criação de sessão resumida.

## Aceite

Exercitar cada fronteira de gravação, inclusive após reinício e continuação concorrente. Repetição não duplica inferência ou cauda. Sem prefixo, compactar informa e mantém versão. Branch de ponto antigo não descobre mensagens futuras. Preservar aprovação antiga e operações in_doubt.

## Comments

- `CompactWithResult` / `Compact` (`internal/modules/execution/context_compaction.go`): routed through explicit `BackstageCommand` (`PriorityCommand`) on the session lane (avoiding recursive lane waits); enforces 20k-token protected tail via `summarizer.SelectTail` (`Completed: true`); returns informative no-op when `PrefixCount == 0` with zero inference/rewrite; reuses valid published Context Mode summaries without extra inference; refuses proposals failing `HasNetGain` (`summarizer.ErrSummaryNoNetGain`); versions journal (`compactionArchiveFormatV2 = 2`) while keeping legacy v0/v1 recovery intact; rewrites checkpoint to `[summary marker] + intact tail` with durable `ContextArchive` segment/page/manifest publication (`PrefixCount: 1, TailStart: 1, RewrittenMarker`).
- `Fork` / `ForkSummaryWithResult` / `ForkSummary` (`internal/modules/execution/session_branch.go`): keeps `ForkSummary` signature compatible for TUI; routes through `BackstageCommand` (`PriorityCommand`); copies archive scope at fork boundary via `ContextArchive.ForkArchive`; enforces 20k tail (intact zero-inference copy when `PrefixCount == 0`); publishes isolated branch manifest preventing access to parent/future segments; preserves legacy `ToolGeneration` and rejects `in_doubt` operations.
- Legacy adoption (`internal/modules/execution/context_lineage.go`): added `RecoverPendingCompactionJournals` (session-scoped) and `AdoptLegacySessionContext` (strict workspace/session lineage isolation, non-destructive narrowing of full-coverage legacy auto compactions with >=20k tail reconstruction, manual compaction chain recovery via `SourceCompactionArchive` with explicit `LegacyGap=true` when durable archive is missing).
- Projection & compatibility (`internal/modules/execution/context_projection.go`, `internal/modules/execution/session_context.go`): accepts rewritten manual marker manifests (`RewrittenMarker != ""`, `PrefixCount == 1`, `TailStart == 1`) and guards tail-widening against treating rewritten markers as original prefix messages.
- Core / CLI / Chat contracts (`internal/core/actions.go`, `internal/ui/cli/sessions.go`, `internal/ui/cli/chat_session.go`): `/compact` and `opera compact` use `CompactWithResult` and expose structured JSON / informative text output; fixed `chat_session.go` `ForkSession` to use execution composition (`core.Open` / `ForkSummaryWithResult`) instead of offline `ProfileInspection`.
- Tests updated/added: `internal/core/context_mode_migration_test.go`, `internal/core/session_context_test.go`, `internal/core/accounting_test.go`, `internal/core/sessions_test.go`, `internal/ui/cli/sessions_test.go`, `internal/ui/cli/chat_session_test.go`.
- Verification passed:
  - `GOWORK=off CGO_ENABLED=0 go build -tags feature_lsp,feature_wasm_ext ./...`
  - `GOWORK=off CGO_ENABLED=0 go test -tags feature_lsp,feature_wasm_ext ./internal/modules/summarizer/... ./internal/modules/execution/... ./internal/core/... ./scripts/...`
  - `GOWORK=off CGO_ENABLED=0 go test -tags feature_lsp,feature_wasm_ext ./internal/ui/cli -run 'TestSession|TestCompact|TestChat|TestFork'`
  - `GOWORK=off CGO_ENABLED=1 go test -race -tags feature_lsp,feature_wasm_ext ./internal/core -run 'TestManualCompaction|TestFork|TestContextMode|TestLegacy'`
  - `GOWORK=off CGO_ENABLED=0 go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./internal/modules/execution/... ./internal/core/... ./internal/ui/cli` (0 issues)

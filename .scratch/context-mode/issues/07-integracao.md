# 07 · Aplicar a visão nas inferências e continuações

Status: done

Dependências — 05, 06

[Contrato e critérios comuns](../spec.md)

## Trabalho

Ligar PrepareContext, settleContext, uso de checkpoint e finalização à revisão publicada. Medir payload hidratado e distinguir contagem estimada. Preservar a ponta vencedora e o sufixo vivo. Projetar avisos em CLI, JSONL compatível, chat e modo acessível. Aplicar a skill opera-tui-ui e DESIGN.md ao implementar TUI.

## Aceite

Capturar requisições de root e filhos com e sem memory, ferramentas grandes e anexos. Conferir ordem, ausência de duplicação, primeira requisição, concorrência, retomada, aviso de janela incompatível, falha urgente e ausência de replay. Validar fluxo com ferramenta indisponível.

## Comments

- **Stage 07A (Core, Execution & Extensions) concluída**:
  - Proveniência e hooks de runner (`internal/core/component_runner.go`, `internal/modules/summarizer/provenance.go`, `internal/modules/execution/{work,board_hook,delegation_scheduler,service,delegation_plan,types,context_read_tool}.go`, `internal/modules/extensions/manager.go`): `WithDurableTranscriptLen` / `WithBoardNotices`, hidratação de imagens `/context` apenas em prompts humanos verificáveis, consentimento de memória ignorando blocos sintéticos (inclusive quando não há prompt humano no transcript), headroom dinâmico e propagação de `ContextReadRootGrant`.
  - Visão publicada e finalização (`internal/modules/execution/{session_context,context_projection,context_notes}.go`, `internal/modules/summarizer/transcript.go`): caminho rápido via `Manifest` publicado + fallback de leitura dupla para `SessionMemory`/compactação manual legada, gate estrito em `Guard.IsContextReadAllowed()`, ordem lógica `3a -> 3b -> 3c -> 4 -> cauda íntegra -> avisos transitórios`, re-medição hidratada (`ContextUsage` estimado + `ContextWarning` estruturado), Backstage em background (Rules/Task abaixo de 60% sem inferência; consolidação >= 60% com ganho líquido), shedding progressivo (`ModeFull -> ModeCompact -> ModeMinimal`), caminho urgente com `tail_reduced`/`emergency_archive`/`window_blocked`/`summarizer_failed` sanitizado, reconstrução de cauda ampla ao expandir janela, `NoteLedger` durável em `session_context_note`, e `settleContextMode` com isolamento estrito de subagentes e promoção via CAS apenas para a ponta vencedora da raiz.
  - Testes: `internal/core/context_mode_integration_test.go` (9 cenários de integração da Seção 4) + `internal/core/session_context_test.go` atualizados; `go build`, `go test`, `go test -race` e `golangci-lint` (0 issues) aprovados.
- **Stage 07B (CLI, JSONL, modo acessível e TUI) concluída**:
  - `internal/ui/cli/output/{warnings,warnings_test}.go`: tipos aditivos `WarningData` e `UsageData`, writers JSONL versionados `context.warning` e `context.usage` (`schema_version: 1`) e `FormatWarning` sanitizado (remove ANSI/CR, sem ` · =` solto, preserva `retained=0` em `tail_reduced`/`emergency_archive`/`window_blocked`).
  - `internal/ui/cli/execution.go`: fiação de `execution.WithContextWarnings` e `execution.WithContextUsage` com canais nunca fechados, mutex de escrita e dreno determinístico antes de `execution.result`; texto envia aviso estruturado sanitizado ao `stderr` e JSONL emite `context.warning` e `context.usage` aditivos.
  - `internal/ui/cli/accessible.go`: fiação de `execution.WithContextWarnings` no loop `select` append-only (sem goroutine extra nem cor/movimento) com dreno antes do status final e saída.
  - `internal/ui/tui/{chat,conversation,footer}.go`: `formatContextWarning` estruturado e sanitizado (com label `Status` em `t.warning.Bold(true)` do tema semântico); rodapé exibe `~… tokens est.` (degradando para `~… est.` / `~…`) quando `ContextUsage.Estimated` é verdadeiro e omite `~`/`est.` apenas quando `CounterVersion` declara contador exato.
  - `TestQuietChatLayout` (`internal/ui/tui/layout_test.go`) e `TestSupervisionRendersBelowComposer` (`internal/ui/tui/subagents_test.go`): atualizadas expectativas de recuo de 2 para 4 espaços deixadas desatualizadas pelo commit `7e3f983` (`contentInset = 4` em `layout.go` / `DESIGN.md`).
  - Testes e lint: `internal/ui/tui/...`, `internal/ui/cli/output/...`, subconjuntos `internal/ui/cli`, `-race` em `tui` e nos novos testes CLI, e `golangci-lint` em `./internal/ui/tui/... ./internal/ui/cli/output/...` aprovados (0 issues; 2 alertas de `gofmt` preexistentes/paralelos apenas em `chat_session_test.go` e `sessions_test.go`, fora do escopo 07B).

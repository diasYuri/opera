# Brief · Etapa 07 — Aplicar a visão publicada nas inferências, continuações, subagentes e UI

Repositório: `/Users/yuri/git/diasYuri/opera`.

## Estado de partida (IMPORTANTE)

Uma tentativa anterior da Etapa 07 foi interrompida por quota no meio do trabalho. Há edições parciais
não commitadas em:

- `internal/core/component_runner.go` (referencia `execution.WithDurableTranscriptLen`, que ainda não existe — o build está quebrado)
- `internal/modules/execution/session_context.go`
- `internal/modules/execution/board_hook.go`, `delegation_scheduler.go`, `work.go`
- `internal/modules/extensions/manager.go`

Primeiro inspecione `git diff` desses arquivos, preserve o que estiver correto, complete ou corrija o restante
e restaure o build. Não use reset/checkout/stash para descartar trabalho das Etapas 01–06 (todas não commitadas
e já validadas).

## Leitura obrigatória

- `.scratch/context-mode/spec.md` ("O que o modelo recebe", "Corte e orçamento", "Pipeline do Backstage",
  "Histórico, migração e compatibilidade")
- `.scratch/context-mode/issues/07-integracao.md`
- `.scratch/context-mode/contract-01.md`
- `AGENTS.md`
- Antes de tocar `internal/ui/tui`: `.agents/skills/opera-tui-ui/SKILL.md`, `DESIGN.md`, `docs/tui-development.md`
- Código das Etapas 02–06:
  - `internal/modules/summarizer/` (`provenance.go`, `groups.go`, `counter.go`, `tail.go`, `window.go`,
    `manifest.go`, `segment.go`, `index.go`, `rules.go`, `notes.go`, `layers.go`, `inference.go`)
  - `internal/modules/execution/` (`backstage.go`, `context_measurement.go`, `context_archive.go`,
    `context_read_tool.go`, `context_layers.go`, `session_context.go`, `service.go`, `managed_run.go`,
    `work.go`, `board_hook.go`, `delegation_scheduler.go`, `delegation_scope.go`, `children_resume.go`, `guard.go`)
  - `internal/modules/extensions/manager.go`
  - `internal/core/component_runner.go`, `component_tools.go`, `session_context_test.go`
  - `internal/ui/cli/` e `internal/ui/tui/` (procure `ContextWarning` e `ContextUsage`)

A Etapa 08 cuidará da migração completa de `/compact`, `opera compact`, `ForkSummary` e journals legados.
Mantenha `context_compaction.go` e `session_branch.go` funcionando e com testes verdes.

## Requisitos

### 1. Proveniência e hook do runner

1. `internal/core/component_runner.go`:
   - Capturar `*agent.Agent` via `agent.Option` e, dentro de `BeforeRequest`, ler `len(a.Snapshot().Transcript)`
     (sem deadlock: `a.mu` é liberado antes de `BeforeRequest`) para passar `DurableTranscriptLen` exato ao
     `PrepareContext`, separando transcript durável de `HookResources` e `BoardNotices` transitórios.
   - Corrigir a hidratação de imagens de `/context`: anexar somente à mensagem humana verificável
     (ignorar `OriginContextMode`, `OriginLegacySummary`, `OriginBoardNotice`, `OriginHookResource`,
     `OriginRuntimeSteer`), nunca cegamente ao último `RoleUser`.
   - Propagar `WithContextReadHeadroom` na execução de ferramentas quando útil e passar `ContextReadRootGrant`
     explícito a filhos quando o escopo de delegação autorizar.
2. Marcar mensagens sintéticas internas com `summarizer.TagMessageDetails`:
   - `work.go` (steering interno → `OriginRuntimeSteer`)
   - `delegation_scheduler.go` (steering → `OriginRuntimeSteer`, atribuição de filho → `OriginChildAssignment`)
   - `board_hook.go` (avisos → `OriginBoardNotice`)
3. `internal/modules/extensions/manager.go`: no scan de consentimento de memória, ignorar mensagens sintéticas
   (`OriginContextMode`, `OriginLegacySummary`, `OriginBoardNotice`, `OriginHookResource`, `OriginRuntimeSteer`).

### 2. Aplicar a visão publicada em `session_context.go` e finalização

1. `PrepareContext`:
   - Construir `ContextObservation` imutável com transcript durável, `HookResources` e `BoardNotices` separados.
   - Verificar disponibilidade via `Guard.IsContextReadAllowed()` (e flag de geração legada). Nunca aplicar uma
     visão que omite prefixo dependente de `session_context_read` quando a ferramenta não estiver disponível;
     cair para comportamento seguro sem anunciar IDs ou ferramentas inacessíveis.
   - Carregar o `summarizer.Manifest` publicado do escopo ativo (privado durante run/filho; compartilhado na raiz),
     com leitura dupla compatível com `SessionMemory` legado quando não houver manifesto.
   - Validar compatibilidade: workspace, sessão, linhagem, digest do prefixo contra o transcript durável,
     contador/modelo e política/geração.
   - Caminho rápido com visão compatível:
     * SystemPrompt (com Memory já resolvida pelo Y) intacto; nunca reparsear, resumir ou contar memória duas vezes.
     * `HookResources` e `BoardNotices` nas posições exigidas, fora da contagem de cauda e arquivo.
     * Bloco Context Mode (3a → 3b → 3c → 4) via `summarizer.RenderContextModeMessage`, marcado `OriginContextMode`
       (omitir índice e síntese sem prefixo arquivado; dica de `session_context_read` só com `ReadToolAuthorized`),
       seguido do sufixo literal íntegro (cauda ≥20k + mensagens novas + pedido ativo fixado quando necessário).
     * Medir de novo a requisição hidratada com `MeasureHydratedRequest`, emitindo `ContextUsage`
       (`Estimated`, `CounterVersion`) e `ContextWarning` estruturado.
   - Agendamento em background via Backstage (sem busca ampla, sumarização ou escrita síncrona no hook):
     * `SubmitObservation(BackstageObserve, dedupKey determinístico)` → `OrganizeContextRevision` +
       `ContextArchive.PublishRevision` + `BackstageMaterialize` assíncrono (`RenderDerivedMarkdown` → `context.md`).
     * Atualizar tarefa e regras mesmo abaixo de 60% (sem inferência quando não há prefixo elegível).
     * Consolidação onerosa só com gatilho de 60% e prefixo novo com ganho (`HasNetGain`). Não reenfileirar a
       mesma entrada quando sistema/ferramentas/cauda dominam.
     * Caminho urgente acima de `InputLimit`: shedding progressivo (`ModeFull → ModeCompact → ModeMinimal`);
       se ainda exceder e houver prefixo comprimível, observação `PriorityUrgent` + `BackstageHandle.Wait(ctx)` com
       cancelamento/prazo; reaplicar revisão nova e remedir.
     * Se ainda exceder (janela incompatível): maior sufixo íntegro viável + `ContextWarning` `tail_reduced`
       (alvo, retido, limite, motivo, ação, estimado) antes do envio. Se nem pedido + mínimo couberem:
       `window_blocked` sem truncar o pedido nem repetir efeitos.
     * Nunca degradar a cauda de 20k por falha/timeout do sumarizador; manter a última revisão válida e registrar causa sanitizada.
2. `session_context_note`: manter commit durável + `BackstageMaterialize` assíncrono e registrar no `NoteLedger`
   (autor, dedupe, consumo único pelo Backstage).
3. `settleContext` / `finishContext` e concorrência:
   - Projeções privadas durante o run; ao concluir a raiz, publicar no escopo compartilhado só se o run vencer a
     ponta (CAS + linhagem/base compatíveis). Nunca promover projeção de filho à raiz.
   - Headless aguarda trabalho final conforme contrato atual; chat responde sem esperar.
4. Subagentes: contexto compartilhado da raiz (somente leitura) + escopo privado (`PrivateRunID = childRunID`),
   tarefa e cauda próprias. Irmãos isolados; leitura da raiz exige `ContextReadRootGrant`.

### 3. CLI, JSONL, modo acessível e TUI

- Projetar `ContextWarning` estruturado (`Code`, `TargetTokens`, `RetainedTokens`, `InputLimit`, `Reason`,
  `Action`, `Estimated`) em texto CLI/headless, JSONL (campos aditivos, sem quebrar schemas), modo acessível
  (append-only, legível sem cor/movimento) e TUI (skill `opera-tui-ui` + `DESIGN.md`: tema semântico em `theme.go`,
  sem cores literais, largura Unicode/ANSI, `NO_COLOR`, `--no-motion`, resize; indicador `~`/`est.` quando
  `ContextUsage.Estimated`; sem quebrar alternate screen, coluna única e foco do composer).
- Investigar `TestQuietChatLayout` e `TestSupervisionRendersBelowComposer` em `internal/ui/tui` (falhavam antes;
  possivelmente pelo commit `7e3f983 Widen TUI content and adjust side margins`). Corrigir ou reportar com causa.

### 4. Testes

- `internal/core/context_mode_integration_test.go` (novo) + ajustes em `session_context_test.go`:
  1. Requisições capturadas de raiz e filho, com/sem memory, ferramentas grandes, `/context` multimodal e imagem inline.
  2. Ordem lógica (System+Memory → Context Mode 3a/3b/3c/4 → cauda íntegra → avisos transitórios), sem duplicação;
     primeira requisição sem índice/síntese (regras/tarefa permitidas).
  3. Imagem de `/context` anexada só ao pedido humano.
  4. Consentimento de memória ignora blocos sintéticos.
  5. Continuações concorrentes preservam ponta vencedora e sufixo vivo; retomada sem replay de efeitos.
  6. Janela pequena emite `tail_reduced` antes do envio; voltar à janela maior reconstrói a cauda pela fonte durável.
  7. Falha/timeout urgente do Backstage não degrada a cauda nem corrompe revisão publicada.
  8. Sem `session_context_read` (perfil restrito ou geração legada), nada inacessível é anunciado.
  9. Isolamento de filhos (sem leitura de irmãos; raiz só com grant; filho nunca sobrescreve manifesto raiz).
- Testes de CLI/JSONL/acessível/TUI para `ContextWarning` estruturado e `ContextUsage` estimado.

## Verificação

```
GOWORK=off CGO_ENABLED=0 go build -tags feature_lsp,feature_wasm_ext ./...
GOWORK=off CGO_ENABLED=0 go test -tags feature_lsp,feature_wasm_ext ./internal/modules/summarizer/... ./internal/modules/execution/... ./internal/modules/extensions/... ./internal/core/... ./internal/ui/cli/... ./internal/ui/tui/... ./scripts/...
GOWORK=off CGO_ENABLED=1 go test -race -tags feature_lsp,feature_wasm_ext ./internal/core -run 'TestContextMode|TestAutomaticSessionContext|TestInteractiveSession|TestChildCompaction|TestOverBudget'
GOWORK=off CGO_ENABLED=0 go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./...
```

Atualize `.scratch/context-mode/issues/07-integracao.md` (`Status: done` + notas). Retorne resumo dos arquivos,
contratos de integração para a Etapa 08 e resultados completos de testes/lint (distinguindo falhas preexistentes).

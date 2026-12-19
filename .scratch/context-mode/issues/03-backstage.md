# 03 · Unificar agendamento e ciclo de vida

Status: done

Dependências — 01

[Contrato e critérios comuns](../spec.md)

## Trabalho

Evoluir execution.Backstage e a composição do core. Introduzir observações imutáveis, jobs de organização e comandos aguardáveis separados de observações descartáveis. Orçar fila e tempo, deduplicar revisões e resolver dependências sem esperas recursivas. Migrar a materialização de notas e reparos do caminho de execução.

## Aceite

Com dois workers ocupados, não perder leituras nem comandos. Validar cancelamento, prioridade, atraso do chat, fechamento, reserva de orçamento e ausência de publicação obsoleta. Verificar que inspeção offline continua passiva.

## Comments

### 2026-12-18 — Stage 03 concluída

- **`internal/modules/execution/backstage.go`**:
  - Estendido `ContextWarning` com `Code`, `TargetTokens`, `RetainedTokens`, `InputLimit`, `Reason`, `Action`, `Estimated` mantendo `Message`, `Key`, `ID`.
  - Unificado agendador `Backstage` com 2 workers por padrão e opções (`WithBackstageWorkers`, `WithBackstageQueueLimit`, `WithBackstageJobTimeout`, `WithBackstageBudgetCheck`), sem goroutines ociosas na construção.
  - Serialização estrita por lane `backstageKey{session, child}` sem manter lock durante I/O ou inferência; justiça round-robin entre lanes por `laneOrder` e ordenação estrita de prioridades (`PriorityUrgent > PriorityCommand > PriorityBackground`).
  - Semântica distinta por fila: observações substituíveis (`BackstageObserve`, `BackstageSettled`, `BackstageMaterialize`) coalescidas por `(lane, kind)` e deduplicadas por `dedupKey` (ativo/enfileirado/concluído sem erro); comandos e leituras (`BackstageRead`, `BackstageCommand`) em fila limitada dedicada (nunca descartados por flood de observações; backpressure explícito com `ErrBackstageQueueFull` e liberação imediata via `context.AfterFunc` em cancelamento).
  - Prevenção e detecção rápida de espera recursiva na própria lane (`ErrBackstageRecursiveWait` em `SubmitCommand` e `BackstageHandle.Wait`).
  - Snapshot imutável `ContextObservation` com cópia profunda (`NewContextObservation`, `CloneMessages`, `CloneTools`).
  - `BackstageHandle.Wait(ctx)`, `SubmitObservation`, `SubmitCommand`, `CancelRun`, `Close(ctx)` idempotente (interrompe admissão, cancela ativos/enfileirados e drena workers) e `Stats()`.
- **`internal/modules/execution/session_context.go`**:
  - Estendido `ContextUsage` com `Estimated` e `CounterVersion`.
  - Migradas chamadas de agendamento para `SubmitObservation` com snapshots imutáveis, `dedupKey` determinístico e prioridade urgente para over-budget.
  - Removida a escrita síncrona de `context.md` do caminho de `session_context_note` e `buildRunRequest`: `session_context_note` persiste primeiro em `SessionMemory` e agenda `BackstageMaterialize` assincronamente (`materializeContext` agenda no Backstage quando fora da lane e executa direto apenas quando já está na lane ou sem Backstage).
  - Adicionada checagem de folga de orçamento (`Work.remainingBudget` / `canRunOptionalBackground`) antes de agendar compactação opcional de fundo.
- **`internal/modules/execution/context_compaction.go`**:
  - Substituído `waitForCompactionLane` por `runOnCompactionLane` via `BackstageCommand` (`PriorityCommand`), garantindo exclusividade na lane sem espera recursiva nem polling.
- **`internal/modules/execution/lifecycle.go` & `internal/core/component_execution_state.go`**:
  - `Service.Close(ctx)` interrompe admissão/cancela Backstage imediatamente e drena via `Backstage.Close(ctx)` antes do fechamento de providers e stores (ordem reversa de dependências via `application`); `execution-state` também registra `scope.Track(backstage.Close)` para rollback limpo em falha parcial. Inspeção offline (`ProfileInspection`) segue 100% passiva sem Backstage.
- **Testes (`internal/modules/execution/backstage_test.go`)**:
  - Cobertura de flood de observações com 2 workers ocupados (zero perda de `BackstageRead`/`BackstageCommand`), backpressure da fila limitada, ordem de prioridade + justiça round-robin, coalescência e deduplicação por `dedupKey`, cancelamento (`CancelRun`, `ctx` e `Close` idempotente), timeout por job, detecção de espera recursiva, imutabilidade de `ContextObservation`, responsividade do chat + materialização assíncrona de `session_context_note`, reserva de orçamento para trabalho opcional, passividade de inspeção offline e stress concorrente de serialização por lane sob `-race`.
  - Validado com `go test` em `./internal/modules/execution/...` e `./internal/core/...`, e `go test -race` em `TestBackstage` e nos testes de contexto de sessão em `internal/core`.

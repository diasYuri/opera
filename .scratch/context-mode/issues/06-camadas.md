# 06 · Organizar regras, tarefa, notas e síntese

Status: done

Dependências — 02, 03, 04

[Contrato e critérios comuns](../spec.md)

## Trabalho

Derivar tarefa de Work e da supervisão. Associar regras a trechos humanos verificáveis. Consolidar notas por revisão e evidências por segmento. Reusar uma inferência estruturada quando útil. Validar stream completo, custo, proveniência e redução. Migrar memória sem reintroduzir o teto fixo de 5.000 bytes.

## Aceite

Cobrir troca de objetivo, revogação, texto citado, tentativa rejeitada, resultado incerto, notas concorrentes e instrução maliciosa vinda de tool. Stream sem término, saída excessiva, erro e retry não podem publicar síntese parcial. Cada seção deve apontar para dados permitidos.

## Comments

- 2026-12-18: Implementadas as camadas determinísticas e síntese incremental da Etapa 06:
  - Regras humanas verificáveis (`internal/modules/summarizer/rules.go`): extração exclusiva de `OriginHumanPrompt` / `OriginHumanControl` com isolamento de escopo (`session`/`task`/`workspace`), substituição (`Superseded` + `ReplacedBy`/`SupersededBy`), revogação com preservação de histórico (`Revoked`), remoção de blocos citados/código/exemplos e rejeição de prompt injection de tools/assistente/runtime steer e tentativas de override de segurança.
  - Notas revisionadas e atribuídas (`internal/modules/summarizer/notes.go`): `NoteRecord` / `NoteLedger` com redaction, limite de 1..1000 bytes UTF-8, deduplicação por `(Author, texto normalizado)`, merge concorrente e controle de consumo (`MarkConsumed`) para evitar reconcatenação.
  - Síntese incremental com proteção local de stream (`internal/modules/summarizer/inference.go`): `ConsolidateContextMode` consolida apenas o delta por grupos atômicos (`HistoryGroup`), fragmenta apenas a cópia de evidência individual gigante com marcadores `[chunk k/N of seg_...]`, impõe teto local de saída em stream (mesmo quando `openai/subscription` remove `max_output_tokens`), exige `StopEvent{Reason: StopReasonStop}`, rejeita citações `seg_...` não autorizadas, valida ganho líquido (`HasNetGain`), contabiliza todas as tentativas/retries e preserva Unicode > 5.000 bytes.
  - Projeção estruturada e espelho derivado (`internal/modules/summarizer/layers.go`): `RenderContextModeMessage` em ordem estrita `3a -> 3b -> 3c -> 4` com marcação `OriginContextMode`, omissão de Índice/Síntese antes da primeira compactação, ocultação de `session_context_read` e IDs quando não autorizado, degradação progressiva (`ModeFull -> ModeCompact -> ModeMinimal`) e `RenderDerivedMarkdown` sem caminhos privados de cache ou segredos.
  - Organizador de execução (`internal/modules/execution/context_layers.go`): `DeriveTaskState` derivado de `Work.Tasks` e supervisão (`DelegationPlan`/`RejectedHistory`/`SupervisionSnapshot`) separando execução, revisão, aceite, rejeição (fora de `ConfirmedDecisions`/`AcceptedOutcomes`), `in_doubt`/incerteza, troca de objetivo e retries de transporte; `OrganizeContextRevision` evitando reindexação recursiva de saídas `session_context_read` (`opera_source_segments`) e bloqueando qualquer manifesto publicável em falha de stream.
  - Corrigido lint `staticcheck QF1001` em `internal/modules/summarizer/provenance.go:304`.

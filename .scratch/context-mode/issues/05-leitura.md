# 05 · Expor busca e leitura paginada

Status: done

Dependências — 04

[Contrato e critérios comuns](../spec.md)

## Trabalho

Registrar session_context_read em internal/core/component_tools.go e execution. Implementar busca, listagem, leitura, paginação e tratamento de origem ausente. Vincular ao runtime, aplicar Guard e compatibilidade da geração antiga. Reconstrução pertence ao Backstage.

## Aceite

Encontrar termo no fim de saída longa elegível, ler páginas Unicode sem sobreposição ou lacuna, rejeitar cursor adulterado e acesso lateral. Validar limites de payload, redaction, geração antiga e ausência de reindexação recursiva.

## Comments

- Implemented `SessionContextReadToolName = "session_context_read"` in `internal/modules/execution/context_read_tool.go` with progressive full-text/phrase search, empty-query index listing, UTF-8 rune-safe pagination (zero overlap / zero gap), HMAC-SHA256 base64url cursors bound to `(scopeKey, revision, action, target, offset)`, payload/token/headroom limits, `contextdata.RedactText` redaction, image reference availability provenance, `opera_source_segments` / `opera_no_reindex` details/metadata markers, strict runtime scope binding (with optional explicit bounded root-prefix grant for children), and urgent `BackstageRead` (`PriorityUrgent`) routing.
- Updated `internal/modules/execution/guard.go`, `internal/modules/extensions/manager.go`, `internal/core/toolpacks.go`, and `internal/core/component_tools.go` for non-mutating read-only/reviewer allowance, audited `ContextReadPolicy`, WASM bridge denial, toolpack registration (`session-context`), and legacy checkpoint generation compatibility (`PreContextReadGeneration` / `PreDelegationGeneration` / `LegacyToolGeneration` / `WithoutContextGeneration`).
- Verified with unit, integration, legacy Gen 3 pending-approval resume, `-race`, `./scripts/...`, and `golangci-lint` (0 issues).

# 04 · Persistir manifesto e reconstruir segmentos

Status: done

Dependências — 02, 03

[Contrato e critérios comuns](../spec.md)

## Trabalho

Implementar revisão, cobertura, páginas de índice, busca textual e origem durável em records e no adapter SQLite. Cache privado no adapter de filesystem. Publicar ponteiro por CAS após completar dependências. Reusar saídas existentes conforme a política. Definir quota e coleta de cache sem afetar revisões em uso.

## Aceite

Remover o cache e reiniciar. Recuperar texto compatível sem inferência, inclusive após avanço de checkpoint. Injetar falhas antes e depois do CAS, digest inválido, concorrência entre processos e branch histórico. Nenhum índice publicado aponta para trecho não confirmado.

## Comments

- 2026-12-18 (Stage 04 implemented):
  - Pure archive types in `internal/modules/summarizer`: [`segment.go`](../../../internal/modules/summarizer/segment.go) (`ContextScope`, `SourceKind`, `SourceRef`, `Segment`, `SegmentPayload`, `BuildSegment`, `FormatSegmentMessages`, `FormatToolOutputText`, full-coverage `ExtractSearchTerms`), [`index.go`](../../../internal/modules/summarizer/index.go) (`IndexEntry`, `IndexPage`, `BuildIndexPage`, `PromptIndexSelection`, `SelectPromptIndex`, `SearchIndexEntries`), [`manifest.go`](../../../internal/modules/summarizer/manifest.go) (`Manifest`, `ManifestBoundary`, `RuleEntry`, `TaskState`, `SummaryLayer`), and [`archive_test.go`](../../../internal/modules/summarizer/archive_test.go).
  - Durable SQLite archive in [`internal/adapters/persistence/sqlite/context_archive.go`](../../../internal/adapters/persistence/sqlite/context_archive.go) + [`context_archive_test.go`](../../../internal/adapters/persistence/sqlite/context_archive_test.go) using backwards-compatible `opera_documents` namespaces (`context-manifests`, `context-segments`, `context-segment-payloads`, `context-index-pages`), transactional append-only idempotency with SHA-256 verification, and concurrent multi-connection CAS manifests; shared errors added to [`internal/modules/records/document.go`](../../../internal/modules/records/document.go).
  - Private filesystem cache in [`internal/adapters/context/filesystem/segment_cache.go`](../../../internal/adapters/context/filesystem/segment_cache.go) + [`segment_cache_test.go`](../../../internal/adapters/context/filesystem/segment_cache_test.go) rooted under `$OPERA_DATA_DIR/cache/context-segments` (`0700`/`0600`, atomic write, SHA-256 verification + corrupt removal, symlink/path-traversal rejection, quota + orphan pruning preserving active segments).
  - Archive & zero-inference reconstructor in [`internal/modules/execution/context_archive.go`](../../../internal/modules/execution/context_archive.go) + [`context_archive_test.go`](../../../internal/modules/execution/context_archive_test.go) (`PublishRevision`, `ReadSegment`, `Search`, `ListIndex`, `ForkArchive`, `PruneCache`, tool-output authorization policy excluding `subagent_*`) wired in [`component_storage.go`](../../../internal/core/component_storage.go) and [`component_execution_state.go`](../../../internal/core/component_execution_state.go) (preserving read-only passive offline inspection without Backstage or cache writes; verified in [`internal/core/context_archive_test.go`](../../../internal/core/context_archive_test.go)).

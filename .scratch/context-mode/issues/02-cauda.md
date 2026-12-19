# 02 · Selecionar cauda íntegra por orçamento

Status: done

Dependências — 01

[Contrato e critérios comuns](../spec.md)

## Trabalho

Implementar seleção pura em summarizer e medição final em execution. Calcular fronteira por grupo, retenção do pedido ativo, versão do contador, custo mínimo, motivo de redução e ganho. Trocar os dois candidatos atuais por uma política coerente. Separar o limite da entrada da meta de retenção.

## Aceite

Cobrir 19.999, 20.000 e 20.001, grupo paralelo cruzando o corte, pedido longo, chamada pendente, imagem, Unicode, janela desconhecida e troca de modelo. Comparar literalmente a sequência protegida. Recusar cortes com resultado órfão e reduções silenciosas.

## Comments

- 2026-12-18 (summarizer portion implemented):
  - Added [`provenance.go`](../../../internal/modules/summarizer/provenance.go): `MessageOrigin` constants, `OriginEnvelope`, `ClassificationContext`, `ClassifyMessage` (strict precedence separating verifiable human input from synthetic/runtime blocks), non-mutating `TagMessageDetails`, `ParseOriginEnvelope`, and hydration/offset-invariant `CanonicalMessageDigest`.
  - Added [`groups.go`](../../../internal/modules/summarizer/groups.go): `MessageIdentity`, `HistoryGroup`, `ErrOrphanToolResult`, and `GroupMessages` (atomic grouping of parallel/interleaved tool calls, orphan tool result rejection, unsettled call tracking, and eligibility filtering).
  - Added [`counter.go`](../../../internal/modules/summarizer/counter.go) and extended [`window.go`](../../../internal/modules/summarizer/window.go): `CounterSpec` (with `Compatible` for model-switch invalidation), `Counter`, `BudgetPolicy`, `DefaultBudgetPolicy`, versioned `NewLocalCounter` (`opera_local_heuristic` `v1`, `Exact: false`, conservative Unicode/code/image + unresolved `ImageReference` calibration), extended `Window` (`OverheadTokens`, `Counter`, `Estimated`, `UnknownWindow`), `MeasureWithPolicy`, `MeasureHydrated`, `MeasureOverhead`, and `ExceedsLimit`, keeping existing `Measure`/`ShouldCompact` backwards-compatible.
  - Added [`tail.go`](../../../internal/modules/summarizer/tail.go) and digest helpers in [`transcript.go`](../../../internal/modules/summarizer/transcript.go): `TailCutReason`, `TailSelectionInput`, `TailSelection`, `SelectTail` (pure 20k-token tail selection, atomic boundaries, pending-call protection, active request pinning, optional-overhead reduction before tail reduction, structured warnings on `CutWindowConstrained`/`CutEmergencyArchive`/`CutBlocked`), and `HasNetGain`.
  - Verified with `GOWORK=off CGO_ENABLED=0 go test -tags feature_lsp,feature_wasm_ext -v ./internal/modules/summarizer/...` and `go vet`.
- 2026-12-18 (execution measurement bridge completed):
  - Added [`context_measurement.go`](../../../internal/modules/execution/context_measurement.go) and [`context_measurement_test.go`](../../../internal/modules/execution/context_measurement_test.go): `MeasureHydratedInput`, `HydratedMeasurement`, `MeasureHydratedRequest`, `ContextUsageFromWindow` (`Estimated: !spec.Exact || window.UnknownWindow`, `CounterVersion: spec.Method+"/"+spec.Version`), and `ContextWarningFromSelection` (`tail_reduced` / `emergency_archive` / `window_blocked`).
  - Verified with `go test`, `-race`, and `go vet`.

# Stage 09 · Avaliação Offline, Evidências e Gates de Aceitação — Context Mode

Data: 18 de dezembro de 2026
SDK fixado: `github.com/diasYuri/y v1.4.0` (sem drift — 1.767 declarações públicas)
Suíte offline: [`internal/core/context_mode_eval_test.go`](../../internal/core/context_mode_eval_test.go)
Escopo: **100% determinístico / offline com provedores simulados. Nenhuma inferência externa paga foi executada.**

---

## 1. Separação entre Validação Mecânica e Qualidade Semântica

- **Comprovado por provedores simulados (este relatório):** invariantes de corte e cauda protegida (`>= 20.000` tokens estimados), igualdade literal da cauda (ordem, IDs, digests, pares tool call/result), ausência de buracos ou duplicação de prefixo, ausência de recompactação sem progresso, recuperação 100% por busca textual e leitura paginada (incluindo meio e fim de saídas >20 KB), separação de gatilho 60% / teto de entrada / meta de cauda, avisos estruturados pré-envio (`tail_reduced`, `emergency_archive`, `window_blocked`), reconstrução de cauda ampla ao expandir janela, extração/revogação de regras com origem humana verificável, isolamento de tentativas de tarefa vs retries de transporte e rejeições de supervisão, reconstrução zero-inferência após perda de cache, isolamento de branches/sessões/filhos, ausência de replay após aprovação, resistência a stream truncado/erro de provider/evicção por quota, contabilização de tentativas e gates de projeto (`check`, `lint`, `matrix`, `inventory`, `-race`, build e smoke offline).
- **Não avaliado aqui (exige avaliação separada autorizada):** qualidade semântica de respostas reais de modelos externos (precisão, omissões e contradições com perguntas fixas sobre histórico compactado).

---

## 2. Resultados da Matriz de Avaliação

### 2.1 Ciclos 1, 3 e 10 — Context Mode vs Baseline Legado

Mesmo histórico sintético com fatos verificáveis plantados no **início/prefixo**, no **meio de saídas de ferramenta >24 KB**, no **fim de saídas >24 KB** e na **cauda recente intacta**. Contador local versionado: `opera_local_heuristic/v1` (`Exact: false`, margem conservadora). Provedor simulado aplica razão `0.88` sobre a estimativa local para medir desvio estimativa vs uso observado.

| Ciclo | Sys+Mem | 3a Regras | 3b Tarefa | 3c Índice | 4 Síntese | 5 Cauda | Raw Transcript | Candidate In | Baseline In | Ganho líquido vs Raw | Sum Calls (Cand) | Reads | Índice (B) | Cache (B) | Busca+Leitura | Cauda Literal | Sem Buraco/Dup |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|:---:|:---:|
| 1 | 33 | 117 | 37 | 224 | 84 | 28.113 | 37.944 | 28.662 | 127 | **+9.315** | 1 | 7 | 512 | 29.582 | **3/3 (100%)** | true | true |
| 3 | 33 | 228 | 37 | 551 | 84 | 28.113 | 57.526 | 29.103 | 127 | **+28.456** | 3 | 26 | 1.792 | 88.530 | **9/9 (100%)** | true | true |
| 10 | 33 | 631 | 38 | 555 | 86 | 28.115 | 126.066 | 29.513 | 127 | **+96.586** | 10 | 87 | 5.760 | 294.690 | **30/30 (100%)** | true | true |

**Totais do sumarizador simulado (razão `0.88` vs estimativa local):**
- **Candidato (Context Mode, delta incremental):** `10` chamadas, `94.136` tokens de entrada simulados (estimativa local conservadora ~`106.973`, delta aproximado `+12.837` / +13,6%), `441` tokens de saída. Preserva **28.115** tokens literais na cauda e **100%** de disponibilidade via busca/leitura para todos os 30 fatos arquivados.
- **Baseline legado (transcript completo, sem cauda de 20k nem arquivo):** `9` chamadas (apenas nos 3 marcos avaliados — ciclos 1, 3 e 10), `156.161` tokens de entrada simulados, `396` tokens de saída. Reduz para `127` tokens mas **perde a cauda recente literal** e **não oferece recuperação progressiva**.
- **Idempotência sem progresso:** reexecutar `OrganizeContextRevision` sobre o mesmo histórico produziu `0` novos segmentos, `0` novas páginas de índice, `nil` de síntese e `0` chamadas extras ao sumarizador em todos os marcos.

### 2.2 Janela padrão de 64k, janela reduzida e retorno à janela maior

- `limits.context_tokens = 64000`, `MaxTokens = 4096`:
  - Gatilho preventivo (60%): **`38.400`**
  - Teto de entrada (`64000 - 4096`): **`59.904`**
  - Meta de cauda protegida: **`20.000`** (distinta do gatilho e do teto)
  - Contador: `opera_local_heuristic/v1` (`exact=false`)
- Troca de janela:
  - Janela pequena incompatível (`InputLimit=15.000`): `retained=9.374`, `code=tail_reduced`, aviso estruturado emitido **antes** do envio (validado também em [`TestContextModeSmallWindowTailReducedExpansionReconstructsAndWindowBlocked`](../../internal/core/context_mode_integration_test.go)).
  - Retorno para janela ampla (`InputLimit=59.904`): cauda íntegra reconstruída da fonte durável (`retained=28.105`, `target_satisfied`).

### 2.3 Erros no meio e fim de logs (>20 KB), regras e estado da tarefa

- Busca e leitura recuperam verbatim os erros `EVAL_MIDDLE_LOG_ERROR_CONN_RESET_771` e `EVAL_END_LOG_ERROR_CHECKSUM_FAIL_992` em saída de ferramenta >24 KB.
- Regras extraídas: `total=3`, `active=2`, `revoked_spaces=true` (regra anterior revogada inativa com histórico preservado; regra falsa injetada em saída de ferramenta ignorada; todas as regras ativas carregam origem humana verificável e digest).
- Tarefa reaberta (`task_1`): `attempt=2` (retry de transporte HTTP 429 com `attempt=9` **não** infla tentativa da tarefa), `rejected=1` (excluída de `AcceptedOutcomes`), `accepted=1`.

### 2.4 Crash, reinício, cache perdido, isolamento e latência

- Exclusão completa de `$OPERA_DATA_DIR/cache/context-segments` e `$OPERA_DATA_DIR/sessions` seguida de reinício reconstrói o segmento com o sentinela exato (`Reconstructed: true`, `0` inferências).
- Acesso cruzado entre sessões rejeitado com `ErrSegmentNotAuthorized`.
- Cobertura complementar já existente e aprovada em `-race`:
  - `TestContextModeConcurrentContinuationsAndApprovalResumeNoReplay` (CAS vencedor preservado + aprovação retomada sem replay de `write_file`).
  - `TestContextModeChildIsolationAndExplicitRootGrant` (isolamento entre irmãos + grant explícito `ContextReadRootGrant`).
  - `TestForkSummaryNoEligiblePrefixAndIsolation` (branch não vê mensagens futuras da origem).
- Latência medida (20 chamadas concorrentes, 0 inferências, 2 workers):
  - `ReadSegment`: `p50=2.54ms`, `p95=17.94ms`
  - `Search`: `p50=102.63ms`, `p95=125.12ms`

### 2.5 Falhas, streams truncados e accounting

- Stream truncado (sem `StopEvent`): erro acionável, `trunc_attempts=1` (sem loop de retry), manifesto `v1` intacto (zero publicação parcial).
- Erro de provider: erro acionável, `err_attempts=1` (tentativa registrada em `OnSummaryAttempt`), manifesto `v1` intacto.
- Evicção por quota (`cache.Prune(ctx, nil, 1)`): `quota_reclaimed_bytes=29.532` removidos do cache descartável; leitura posterior reconstrói do SQLite (`Reconstructed: true`).

---

## 3. Achados e Correções Aplicadas na Etapa 09

1. **Violação de fronteira arquitetural em teste CLI (`make check`):** [`internal/ui/cli/accessible_activity_test.go`](../../internal/ui/cli/accessible_activity_test.go) importava `github.com/diasYuri/y/pkg/agent/agenttest` dentro de `package cli`. Substituído por stub mínimo de `providers.Provider` sem novo import.
2. **Lint `nilerr`:** corrigido retorno explícito de `filepath.SkipDir` em `dirSizeBytes` ([`internal/core/context_mode_eval_test.go`](../../internal/core/context_mode_eval_test.go)).
3. **Observação não-bloqueante registrada:** em `OrganizeContextRevision`, `result.Changed` pode ser `true` mesmo sem novos segmentos/páginas/resumo quando `Manifest.Base`/`PublishedAt` mudam no hash; o caminho em produção já evita trabalho/inferência repetida por deduplicação e `callsAfterNoop == callsBeforeNoop` foi comprovado nos ciclos 1, 3 e 10.
4. **Impacto de digest da skill embarcada `opera`:** a atualização de `references/{develop,operate,extend}.md` altera o digest SHA-256 do catálogo de skills embutido (`SkillGeneration`). Checkpoints pré-builtin continuam aceitos via `LegacyDigest`; documentado em ADR 013 e `docs/operations.md` para não fazer downgrade incompatível.

---

## 4. Documentação, ADR e Referências Embarcadas Atualizadas

- `docs/adr/013-session-context-compaction.md` e `docs/adr/README.md`
- `docs/tools.md`, `docs/cli-contract.md`, `docs/usage.md`, `docs/configuration.md`, `docs/operations.md`
- `internal/adapters/skills/filesystem/builtin/opera/references/{develop,operate,extend}.md` (`SKILL.md` preservado como índice curto)

---

## 5. Resultado dos Gates de Validação

| Gate | Comando | Resultado |
| --- | --- | --- |
| Check completo | `make check` (`GOWORK=off CGO_ENABLED=0 go run ./scripts check`) | **PASS** (format, arquitetura, `go mod verify`, `go vet`, `go test ./...`, `testdata/sdk-consumer`, build CGO-free) |
| Lint | `make lint` (`golangci-lint v2.15.0`) | **PASS** (`0 issues.`) |
| Matriz multiplataforma | `make matrix` (`linux/darwin/windows` × `amd64/arm64` + test binaries) | **PASS** (6/6 targets) |
| Inventário SDK | `make inventory` | **PASS** (`1767` declarações `y v1.4.0`, zero drift em `docs/y-public-api.json`, `go.mod`, `go.sum`) |
| Race detector | `GOWORK=off CGO_ENABLED=1 go test -race -tags feature_lsp,feature_wasm_ext ./...` | **PASS** (todos os pacotes, 0 data races) |
| Build & Smoke offline | `make build` + `./bin/opera --help`, `--version`, `doctor --format jsonl` | **PASS** (binário `./bin/opera` removido após o smoke) |
| Avaliação Stage 09 (`-v`) | `GOWORK=off CGO_ENABLED=0 go test -count=1 -tags feature_lsp,feature_wasm_ext -v ./internal/core -run 'TestContextModeEvaluation'` | **PASS** (5/5 cenários, `3.814s`) |

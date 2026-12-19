# 09 · Avaliar fidelidade, custo e liberar a mudança

Status: done

Dependências — 08

[Contrato e critérios comuns](../spec.md)

## Trabalho

Executar matriz de aceitação da especificação com fixtures offline. Comparar fluxo atual com candidato em simulação determinística. Atualizar ADR e índice, contratos CLI, uso, configuração, ferramentas, operações, referências embarcadas afetadas e compatibilidade do digest. Documentar ativação e reversão.

## Aceite

Registrar resultados por cenário e contador, diferenças de qualidade e custo e limites restantes. Rodar gates do projeto, race, smoke offline e verificações de terminal aplicáveis. Não executar inferências externas pagas sem autorização. Liberar somente com recuperação validada e invariantes atendidas.

## Comments

- **Relatório completo:** [evaluation-09.md](../evaluation-09.md)
- **Suíte determinística offline:** `internal/core/context_mode_eval_test.go` (5/5 cenários PASS em `3.814s`; 0 inferências externas pagas).
  - Ciclos 1/3/10: cauda literal intacta (`28.113–28.115` tokens), ganho líquido vs transcript bruto até `+96.586` tokens (ciclo 10), busca+leitura `3/3`, `9/9`, `30/30` (100% inclusive meio/fim de saídas >24 KB), zero recompactação sem progresso; sumarizador simulado delta `94.136` in (10 calls) vs baseline full-transcript `156.161` in (9 calls nos 3 marcos, sem cauda protegida).
  - Janela 64k (`threshold=38.400`, `input_limit=59.904`, `tail_target=20.000`, `opera_local_heuristic/v1`), aviso `tail_reduced` em janela pequena e reconstrução ampla (`28.105`) ao expandir.
  - Erros >20 KB pesquisáveis, regra revogada inativa com histórico e origem humana verificável, tentativa da tarefa `2` isolada de retry HTTP 429 (`9`) e rejeição excluída de aceitos.
  - Cache wipe + restart com reconstrução zero-inferência, isolamento cross-session, latência concorrente (`read p50=2.54ms p95=17.94ms`, `search p50=102.63ms p95=125.12ms`).
  - Stream truncado e erro de provider sem publicação parcial nem retry loop; evicção por quota (`29.532 B`) reconstruível do SQLite.
- **Correções durante validação:** removido import `agenttest` proibido em `internal/ui/cli/accessible_activity_test.go` (descoberto por `make check`) e corrigido `nilerr` em `dirSizeBytes` (`context_mode_eval_test.go`).
- **Docs, ADR e skill embarcada atualizados:** `docs/adr/013-session-context-compaction.md`, `docs/adr/README.md`, `docs/tools.md`, `docs/cli-contract.md`, `docs/usage.md`, `docs/configuration.md`, `docs/operations.md`, `internal/adapters/skills/filesystem/builtin/opera/references/{develop,operate,extend}.md`.
- **Gates:** `make check` PASS, `make lint` PASS (`0 issues.`), `make matrix` PASS (6/6 targets), `make inventory` PASS (`1767` declarações `y v1.4.0`, zero drift), `go test -race -tags feature_lsp,feature_wasm_ext ./...` PASS, `make build` + smoke offline (`--help`, `--version`, `doctor --format jsonl`) PASS (`./bin/opera` removido). Sem commits.

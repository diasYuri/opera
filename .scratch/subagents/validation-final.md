# Integração e validação dos subagentes

Este relatório consolida os resultados das etapas 01–08. Os relatos individuais
registram o estado de cada frente antes da integração. A delegação está disponível por padrão em execuções novas. Nenhuma configuração pessoal foi alterada.

## Evidência por etapa

| Etapas | Evidência |
| --- | --- |
| 01–03 | [Contratos e posse](validation-foundation.md) e [fixture de retomada](validation-legacy.md). O Opera preserva o registro antigo e não importa a extensão de subagentes do Y. O lock ocupado impede nova admissão antes do CAS. |
| 04 | [Planejamento](validation-04.md). A tarefa vinculada só conclui após revisão. Nós do pai aguardam as dependências antes de reservar escopo. A revisão precisa corresponder à tentativa. |
| 05 | [Quadro](validation-05.md). A entrega transitória participa do cálculo de contexto e orçamento. O cursor avança por confirmação explícita. |
| 06 | [Supervisão](validation-06.md). Os testes de disputa, morte do processo e nova admissão foram repetidos dez vezes. Os subprocessos usam um timer para permanecer vivos até o encerramento forçado. |
| 07 | [CLI e TUI](validation-07-ui.md). A validação de escopo agora distingue atribuição restrita de operação sem plano. Isso corrigiu as falhas de shell, administração de extensões e arquivo de saídas grandes. |
| 08 | [ADR 016](../../docs/adr/016-delegation.md), [limites](../../docs/configuration.md) e [recuperação](../../docs/operations.md). O registro das ferramentas independe de uma opção de configuração. |

## Cenário integrado

O teste [A/B/C](../../internal/core/subagent_integration_stage78_test.go) usa o
runtime do Opera, SQLite e provider roteirizado. B envia uma mensagem privada.
A lê, sofre uma falha recuperável e volta na tentativa 2 com o histórico.
O pai recusa evidência da tentativa 1. B permanece na primeira tentativa.
C só inicia após o aceite de ambos e executa uma vez. Uma execução levou 1,222 s,
com 17 chamadas ao provider e dois filhos ativos ao mesmo tempo.

A [comparação offline](../../docs/f3-validation.md#local-delegation-and-recovery)
mede o tempo total até a integração. No cenário curto, a sobreposição economizou
41 ms nas atribuições, mas o custo de coordenação levou o total de 129 ms para
145 ms. Foram quatro chamadas locais contra oito com delegação. Estimativas
de tokens e atrasos simulados não medem custo real do provedor.

## Limites

- Sem daemon. A árvore requer resume/retry explícito após morte do processo.
  O processo anterior precisa liberar o lock. Não há substituição forçada
  de um executor vivo que ignore cancelamento. O retry depende do estado
  recuperável e acontece na espera ou reconciliação da árvore.
- As escritas permanecem serializadas no processo. O workspace compartilhado
  não isola efeitos de outras instâncias. A mensagem não autoriza efeitos.
- O teste de morte usa subprocesso real. Os testes de efeitos incertos usam
  registros preparados. Não foram feitas chamadas pagas ou testes live.
- O teste PTY foi executado em macOS. A compilação cruzada, inclusive do teste
  ConPTY, não equivale à execução nativa em Windows ou Linux.

## Verificação final

Todos os comandos abaixo passaram com a implementação integrada.

- `rtk proxy make check` incluindo vet, testes, consumidor do SDK e build sem CGO.
- `rtk proxy make lint` com zero apontamentos.
- `rtk proxy make inventory` com 1767 declarações públicas do Y v1.4.0, sem alteração do inventário.
- `rtk proxy make matrix` para Linux, macOS e Windows em amd64 e arm64.
- `rtk proxy env GOWORK=off CGO_ENABLED=1 go test -race -tags feature_lsp,feature_wasm_ext ./...`.
- `go mod tidy -diff`, `git diff --check`, verificação dos links locais, CLI offline
  com `--help`, `--version` e `doctor --format jsonl` em diretórios isolados.
- Teste nativo `TestTerminalRestoredWithAlternateScreen` e compilação separada da suíte TUI para Windows amd64.

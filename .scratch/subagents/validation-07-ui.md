# Validação da etapa 07 — projeções de supervisão e TUI

Validado em 16/12/2026 no checkout compartilhado. Sem commit e sem delegação.

## Implementado

- `execution.Work.Supervision` entrega uma projeção read-only de plano e
  atribuições com estado, motivo categorizado, tentativa, disponibilidade/tipo
  de evidência, checkpoint e próxima ação. Não inclui objetivos, prompts,
  mensagens, texto de revisão, tokens ou posse de processo.
- `/agents`, snapshots da TUI, `sessions inspect|export` e o novo
  `sessions supervision <run-id>` usam a projeção. A TUI mostra campos seguros,
  limita linhas por largura/altura e descarta snapshots com run/geração antigos.
- Eventos de execução e `sessions events` acrescentam `supervision` apenas aos
  eventos de tools que alteram plano/supervisão. Eventos comuns mantêm o formato
  JSONL anterior. Payloads `subagent_*`, resultados privados, argumentos de
  spawn/plano/revisão, erros associados, chaves de idempotência e correlação são
  omitidos ou reduzidos a metadados seguros.
- A inspeção preserva o wire format armazenado de `Child`; a saída de inspeção
  apaga prompts, nomes, mensagens/resultados privados e erros livres de filhos,
  limpa payloads de tools de delegação no transcript, e omite saídas arquivadas
  dessas tools. A leitura continua offline e não cria provider.

## Evidência executada

- `rtk proxy env GOWORK=off CGO_ENABLED=0 go test -tags feature_lsp,feature_wasm_ext ./internal/modules/execution ./internal/ui/tui -count=1 -timeout=180s` — passou. Inclui projeção legada/nova, redaction de eventos e inspeção, JSONL comum compatível, foco/draft, mensagem stale, `NO_COLOR` vazio, no-motion, acessibilidade textual, resize e testes PTY existentes.
- `rtk proxy env GOWORK=off CGO_ENABLED=0 go test -tags feature_lsp,feature_wasm_ext ./internal/core -run '^TestAgentsCommandReturnsSafeSupervisionProjection$' -count=1 -timeout=120s` — passou.
- `rtk proxy env GOWORK=off CGO_ENABLED=0 go test -tags feature_lsp,feature_wasm_ext ./internal/ui/cli -run 'Test(SessionsInspectionDoesNotLoadProviderOrCredentials|AccessibleActivityDisplayUsesConfirmedResponses)$' -count=1 -timeout=120s` — passou.
- `rtk proxy env GOWORK=off CGO_ENABLED=1 go test -race -tags feature_lsp,feature_wasm_ext ./internal/modules/execution ./internal/ui/tui -count=1 -timeout=240s` — passou.
- `rtk proxy git diff --check` — passou.

## Falhas e lacunas

- A suíte completa `./internal/ui/cli` foi executada e falhou em testes de
  Memory/WASM com `uncertain effect scope outside the declared assignment
  scope`. O checkout compartilhado contém a frente de escopo em
  `internal/modules/execution/delegation_scope.go` e mudanças em `guard.go`;
  ela classifica tools de mutação sem escopo conhecido como bloqueadas. Não
  alterei esses arquivos, que estão fora desta frente.
- `TestLargeToolOutputIsInspectableAfterVisualTruncation` também falhou porque
  nenhum output arquivado foi criado. O fixture usa uma tool customizada de
  mutação sem escopo reconhecido; o guard compartilhado bloqueia esse caso antes
  da execução. Não alterei o guard.
- `make check`, `make lint`, `make matrix` e `make inventory` não foram
  executados. O cenário integrado A/B/C não foi exercitado nesta frente de UI;
  a integração foi indicada como trabalho separado. Não houve chamada a provider
  pago/externo.

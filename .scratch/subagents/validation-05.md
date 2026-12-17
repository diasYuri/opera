# Validação da etapa 05 — quadro de colaboração

Implementação feita no checkout compartilhado, sem commit e sem alterações no
repositório Y. O quadro fica em `internal/modules/execution`, no documento CAS
`subagent_boards` indexado pela raiz da árvore. O documento guarda mensagens
imutáveis, sequência, recibos de idempotência, ACLs e cursores.

## Contratos de integração

- `(*Work).RegisterBoard(*tools.Registry) error` registra `subagent_post` e
  `subagent_read`. A implementação não consulta `Work.DelegationMode` nem
  configuração. A chamada de `Work.Register` por padrão já está presente
  nas mudanças compartilhadas da etapa 04 (`internal/modules/execution/work_tools.go`).
- O adapter de records precisa implementar CAS. O quadro falha fechado no
  registro e na escrita sem esse contrato; não altera schema SQLite.
- A identidade do remetente e do leitor vem de `ToolRequest.RunID`; um
  `Identity.RunID` preenchido precisa coincidir. O run precisa estar ativo. Para
  filhos, a posse local atual também é validada por `Work.ValidateClaim`. O
  destinatário `to`, quando usado, precisa pertencer à mesma árvore.
- Raiz tem leitura e publicação. Membros herdam ambas por padrão; o host pode
  definir separadamente `BoardPermission{Read, Write}` com
  `Work.SetBoardPermission`. A ACL não é uma tool e texto de mensagem não a
  altera. A autorização é revalidada antes da CAS e novamente contra a ACL no
  mesmo documento CAS da operação.
- Mensagens sem destinatário são comuns à árvore. Mensagens privadas só aparecem
  ao destinatário; a raiz recebe mensagens comuns e as endereçadas à raiz.
  Branches usam seu próprio run ID como raiz, sem herdar board, histórico ou
  cursor da origem.
- A sequência cresce por CAS. Repetição de `IdempotencyKey`/`RequestID`/ID de
  tool com o mesmo payload retorna o recibo anterior; payload diferente falha.
  Um middleware específico dos dois nomes preserva a chave original no contexto
  e evita o replay do Registry Y antes de a comparação de fingerprint do Opera
  ocorrer. Os demais nomes não são alterados.
- `subagent_read` entrega até 32 mensagens e no máximo 16 KiB serializados. O
  `cursor` retornado precisa ser
  enviado explicitamente para confirmar a página anterior; cursores adiantados
  ou regressivos falham. Falha antes do ack permite replay. A entrega em contexto
  limita o conteúdo a 16 KiB por ponto seguro.
- As tools do board não herdam a permissão de spawn e não passam pela checagem de
  escopo de paths de workspace; identidade, ACL e árvore continuam verificadas
  pelo host nos documentos do board.
- `Work.DecorateBoardRequest` é chamado no `beforeRequest` do runner somente
  quando `subagent_read` está entre as tools anunciadas. Ele anexa atualizações
  com rótulo de dado não confiável, sem ack ou wakeup. Mensagens permanecem até
  remoção explícita dos dados da sessão; não há TTL ou operação de limpeza do
  board nesta etapa.
- Mensagens são limitadas a 4 KiB após sanitização; ANSI e controles são
  removidos, UTF-8 inválido é substituído, e padrões comuns de bearer/API keys
  são redigidos. Cada árvore falha com erro explícito ao ultrapassar 1 MiB. O
  audit de tools mantém hash e metadados e omite argumentos do board. Os
  descritores são marcados sensíveis para desativar cache compartilhado, e a
  política Opera os trata como colaboração interna autorizada pelo host, sem
  exigir aprovação de efeito externo.

## Evidência executada

- `GOWORK=off CGO_ENABLED=0 go test -tags feature_lsp,feature_wasm_ext ./internal/modules/execution -run 'Test(RegisterBoard|Board)' -count=1 -timeout=120s` — passou.
- `GOWORK=off CGO_ENABLED=1 go test -race -tags feature_lsp,feature_wasm_ext ./internal/modules/execution -run 'Test(RegisterBoard|Board)' -count=1 -timeout=180s` — passou.
- `GOWORK=off CGO_ENABLED=0 go test -tags feature_lsp,feature_wasm_ext ./internal/core -run 'Test(WorkerChildrenApprovalRecoveryAndTaskIdentity|WorkerParallelReadsAndSerializedWrites|NestedChildrenYieldSingleWorkerSlot|WorkerDenialDoesNotAuthorizeAnotherChild)' -count=1 -timeout=180s` — passou.
- Testes novos usam SQLite real e cobrem registro direto de `RegisterBoard`, posts concorrentes e CAS monotônico, deduplicação e payload divergente, leitura privada/comum e isolamento de branch, leitor somente, autor/identidade forjados, cursor e replay, quotas de mensagem/árvore/página, sanitização, ausência de alteração em tasks, notificação sem ack/wakeup, audit sem conteúdo e histórico lido por raiz e filho após fechar e reabrir SQLite.

## Lacunas para ligação posterior

- O limite de 1 MiB é também limite de retenção: ao encher, o board preserva o
  histórico e recusa nova escrita. A integração 07/08 precisa decidir retenção,
  expiração ou remoção explícita da sessão antes de produção de longo prazo.
- Os testes exercitam concorrência de goroutines sobre SQLite e reabertura do
  arquivo; ainda não há teste multi-processo específico para posts simultâneos do
  board. O teste após reinício restaura a claim do filho para simular a retomada;
  a prova de recuperação segura da posse pertence à etapa 06. O CAS do adapter é
  o mecanismo comum a processos.
- Notificações chegam apenas no próximo pedido ao provider e só quando a tool de
  leitura está anunciada; agentes ociosos não são acordados. Um filho em outra
  execução recebe o histórico ao retomar.
- A sanitização cobre ANSI, controles e padrões comuns de segredo, mas não é um
  detector geral de conteúdo sensível. Consumers devem continuar evitando postar
  credenciais ou dados privados.
- A suíte completa, `make check`, lint, matrix e inventory não foram executados
  nesta etapa; foram executados os testes offline direcionados acima.

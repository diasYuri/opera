# Validação da etapa 06 — Recuperação segura

Validado em 16/12/2026 no checkout compartilhado. Nenhum commit foi criado e o
repositório Y não foi alterado.

## Implementado

- O adapter `internal/adapters/processlock` adquire lock exclusivo por filho:
  `flock` em Unix e `LockFileEx` no Windows. O ID vira nome de arquivo por hash,
  evitando caminhos derivados de entrada externa. O lock permanece no adapter
  SQLite, ao lado do banco, e o kernel o libera quando o processo morre.
- `Work.launch` e a execução direta de filho mantêm a posse do processo desde
  antes do claim até a gravação do resultado. Um lock ocupado identifica um
  executor ainda vivo. Um `ChildRunning` sem lock só é recuperado depois de
  adquirir o lock e confirmar que não há job local ativo; ausência da capacidade
  de lock falha fechada para esse caso.
- Na recuperação, o Opera lê operações e checkpoint antes de despachar. Uma
  operação pendente bloqueia a retomada, grava estado `in_doubt`/código 4 e não
  inicia outro runner. Um checkpoint Y concluído reconstitui o resultado do
  filho sem repetir inferência ou tools; checkpoint concluído sem resultado
  durável falha fechado. Um checkpoint com aprovação pendente reconstrói e
  persiste a mesma decisão no metadata do filho antes de expô-la ao pai. Sem
  checkpoint e sem operação pendente, a mesma identidade pode iniciar o run
  inicial.
- O contador e o vencimento do backoff são gravados por CAS no documento do
  filho e não aparecem no JSON público legado. Há no máximo duas retomadas
  automáticas, com atrasos de 1 s e 4 s mais jitter determinístico limitado a
  20%. Só uma falha de execução marcada `recoverable` pelo Y e confirmada pelo
  checkpoint é retomada enquanto a raiz aguarda; cancelamento explícito, erro
  determinístico e `in_doubt` não geram retry automático.
- `Wait` mantém a assinatura. `Wait`/`WaitChildren` e `Recover` compartilham o
  caminho de retomada. `Close` cancela e drena os jobs locais; o lock só é
  liberado depois da finalização/drain ou pela morte do processo. Cancelamento
  explícito não esconde operação pendente: o pai ainda recebe código 4.

## Contratos de integração

- A etapa 06 usa o `Work.Recover` chamado pelo fluxo de resume existente e não altera
  configuração, prompts, Guard nem `AgentOption`.
- A etapa 05 continua dona de `RegisterBoard`; o quadro não muda o contrato de
  posse. Stores alternativos que precisem recuperar um `ChildRunning` devem
  implementar estruturalmente
  `TryChildProcessLock(context.Context, string) (func(), bool, error)`. O adapter
  SQLite fornece esse método. Stores sem ele ainda podem executar uma nova
  admissão, mas não podem tomar posse de um filho `running` após queda.
- `SpawnIdempotent` e `Wait` mantêm suas assinaturas. A versão CAS continua no
  `records.Document`; retry/backoff ficam em campos internos do payload e não
  alteram o formato JSON de `Child` exposto pelas tools.
- A integração 07/08 ainda precisa validar conjuntamente revisão/aceite,
  colaboração, retomada, compatibilidade dos dados e composição padrão. Não foi
  aberta alteração no Y nem usada API privada do SDK.

## Evidência executada

- `rtk proxy env GOWORK=off CGO_ENABLED=0 go test -tags feature_lsp,feature_wasm_ext ./internal/adapters/processlock ./internal/adapters/persistence/sqlite ./internal/modules/execution -count=1 -timeout=180s` — passou. Inclui morte real de subprocesso que possuía o lock, lock ainda ocupado, retomada antes do checkpoint, operação pendente após queda, checkpoint concluído antes de salvar outcome ou após projeção interrompida, aprovação pendente, limites/backoff, cancelamento e drain.
- `rtk proxy env GOWORK=off CGO_ENABLED=0 go test -tags feature_lsp,feature_wasm_ext ./internal/core -run 'Test(WorkerChildren|WorkerParallelReads|WorkerCancellation|NestedChildren|WorkerDenial)' -count=1 -timeout=180s` — passou.
- Execução dirigida com `CGO_ENABLED=1 go test -race` para os adapters, execution e core nos mesmos cenários de recuperação e workers — passou.
- Compilação do adapter para `GOOS=windows GOARCH=amd64` e `GOOS=darwin GOARCH=arm64` via `go test -c` — passou.
- `rtk proxy git diff --check` — passou.

Os cenários de queda usam um subprocesso real para provar aquisição/liberação do
lock e fixtures duráveis para representar os limites antes do checkpoint, com
operação pendente e com checkpoint concluído. Não foi morto um processo durante
uma chamada live de provider; nenhum teste pago ou externo foi executado.

## Lacunas restantes

- Não foram executados `make check`, `make lint`, `make matrix`, `make inventory`
  nem smoke CLI: esta validação ficou nos testes offline direcionados da etapa e
  nas duas compilações nativas do adapter.
- O cenário de morte após efeito confirma bloqueio a partir do registro durável
  `pending`; não simula o instante interno de cada provider/tool. A chamada que
  já começou continua incerta e requer reconciliação explícita.
- A integração final 07/08 deve validar o estado agregado da árvore e preservar
  a revisão do pai antes de liberar dependências. As lacunas de fixture agregado
  e medição de custo listadas em `validation-foundation.md` permanecem abertas.

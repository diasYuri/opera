# Fundação das etapas 01–03

Validado em 16/12/2026 no checkout compartilhado do Opera. Nenhuma alteração foi
feita no repositório Y e nenhum teste externo pago foi executado.

## Implementado

- **01 — Contrato congelado:** fixture sanitizada em
  `internal/modules/execution/testdata/subagents/legacy_children.json` cobre
  queued, running, waiting_approval, completed, failed, canceled e o estado
  interrupted apresentado ao consumidor. Testes verificam a forma JSON plana,
  `result` legado opaco, `outcome` do Opera, `version`, `task_id`, cancelamento
  explícito e campos desconhecidos no registro e em `request`. O cenário offline
  em `internal/core/worker_test.go` executa dois irmãos e um neto com um único
  slot. Testes existentes continuam fixando digest de perfil, geração de tools,
  checkpoint, aprovação e inspeção.
- **02 — Extração:** `Child` e seu codec agora pertencem a execution; não há
  import de `pkg/extensions/subagents` em `internal/modules/execution`. Os quatro
  handlers de subagent e os handlers `task_*` são registrados por funções
  separadas dentro do mesmo pack. O JSON público dos filhos e os schemas das
  tools permanecem compatíveis; `result` Y continua opaco e separado de
  `outcome`. A versão CAS segue em `records.Document`, separada do `version`
  legado do payload.
- **03 — Posse e conclusão:** cada admissão grava a intenção por CAS antes de
  salvar metadados e despachar. A chave idempotente resolve a um ID estável por
  pai; a impressão digital recusa reutilização com payload diferente. Retry
  depois de falha ao salvar metadados reusa a intenção e repara os metadados.
  Claim registra tentativa e proprietário no documento SQLite por CAS, o que
  deixa apenas um processo vencedor. Resume direto de aprovação usa uma nova
  tentativa; `Execute` e `Start` centralizam sua finalização no mesmo caminho.
  Cancelamento explícito é persistido antes de cancelar o contexto. Finalização
  exige tentativa/proprietário atuais, é idempotente e dá precedência a erro
  sobre `exit_code=0`. O Guard valida a posse antes de encaminhar cada tool call.

## Evidência executada

- `rtk proxy env GOWORK=off CGO_ENABLED=0 go test -tags feature_lsp,feature_wasm_ext ./internal/modules/execution ./internal/core -run 'Test(AdmissionRetryRepairsMetadataWithoutDuplicatingIntent|ChildAdmissionIsIdempotentAndRejectsPayloadReuse|LegacyChild|ChildClaim|CancellationAndFinalization|ChildFinalizesOnce|ProcessCancellationFinalizes|ChildToolDescriptors|ChildWait|WorkerChildren|WorkerParallelReads|WorkerCancellation|NestedChildren|WorkerDenial)' -count=1 -timeout=90s` — passou.
- `rtk proxy make check` — passou: `go mod verify`, `go vet ./...`, testes,
  consumidor SDK com `-mod=readonly` e build.
- `rtk proxy make lint` — passou, zero issues.
- `rtk proxy make matrix` — passou para Linux, macOS e Windows amd64/arm64.
- `rtk proxy make inventory` — passou; 1767 declarações públicas do Y v1.4.0,
  sem alteração em `go.mod`/inventário.
- `rtk proxy env GOWORK=off CGO_ENABLED=1 go test -race -tags feature_lsp,feature_wasm_ext ./internal/modules/execution ./internal/core -run 'Test(AdmissionRetryRepairsMetadataWithoutDuplicatingIntent|ChildAdmissionIsIdempotentAndRejectsPayloadReuse|LegacyChild|ChildClaim|CancellationAndFinalization|ChildFinalizesOnce|ProcessCancellationFinalizes|ChildToolDescriptors|ChildWait|WorkerChildren|WorkerParallelReads|WorkerCancellation|NestedChildren|WorkerDenial)' -count=1 -timeout=120s` — passou.
- Smoke local do binário: `./bin/opera --help`, `--version` e
  `doctor --format jsonl` — todos saíram com código 0. Doctor indicou somente a
  ausência opcional de `typescript-language-server`; não contatou provider.
- Busca de import em `internal/modules/execution` por
  `github.com/diasYuri/y/pkg/extensions/subagents` — sem ocorrências de import.

## Contratos para as etapas 04–06

- A admissão durável vive no documento `children`; o ID determinístico é
  derivado do pai e da chave idempotente, e a impressão digital vincula o
  payload. A associação inicial de nó é `task_id` quando disponível. O registro
  mantém detalhes internos de admissão, tentativa e posse no SQLite; esses
  campos não são expostos no JSON público de filho.
- Store usado para admitir ou reivindicar filhos precisa implementar CAS. Sem
  CAS, admission falha fechado. Escritas de metadados Y e do documento de filho
  não são uma transação única; uma repetição com a mesma chave repara o passo
  ausente.
- `running` com proprietário persistido não é convertido em interrupted só
  porque falta job no mapa local. Claim concorrente recebe `ErrChildOwned` e não
  inicia outro runner. Para tomar posse após queda do processo, etapa 06 precisa
  provar que a posse antiga terminou antes de limpar/substituir o proprietário.
- `ChildInterrupted` é distinto de `ChildCanceled` explícito. Operações já
  iniciadas podem continuar incertas após cancelamento; a checagem do Guard
  impede novas tool calls do claim vencido, mas não desfaz efeitos já enviados.
- Contrato de tools segue sendo `subagent_spawn`, `subagent_list`,
  `subagent_wait`, `subagent_cancel`; a chave idempotente vem dos metadados da
  chamada (`IdempotencyKey`, `RequestID` ou ID da tool call), sem novo argumento
  no schema.

## Lacunas registradas

- O fixture novo cobre integralmente o registro de filho, e testes existentes
  cobrem checkpoints, aprovações, digest de perfil, geração e inspeção; ainda
  não foi criado um fixture agregado sanitizado de sessão/checkpoint/tool
  generation para comparação binária antes/depois.
- Não há medição comparativa de tempo e tokens da linha de base. O cenário novo
  usa provider fake e valida a sobreposição/hierarquia funcional; nenhum run
  live foi usado para medir custo.
- A posse usa CAS durável, mas ainda não tem lock de processo com recuperação
  automática após crash. A janela entre claim e início do runner fica bloqueada
  até a prova de término prevista para a etapa 06. Os testes multi-processo
  exercitam a disputa do claim no SQLite; não simulam morte em cada instrução do
  despacho.
- A verificação de posse acontece antes de cada chamada de tool; ela não pode
  reverter uma chamada externa que já começou antes da observação do
  cancelamento. Resultado incerto permanece código 4 e requer reconciliação.

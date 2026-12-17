# Validação da etapa 04 — planejar e executar trabalho independente

Implementada no checkout compartilhado, sem commit, sem delegação e sem
alterações no repositório Y. As mudanças de 01–03 foram preservadas. Não alterei
`launch`, `Recover` nem `child_ownership`; `SpawnIdempotent` e `Wait` mantêm as
assinaturas existentes.

## Implementado

- O pack work registra planejamento, revisão e quadro por padrão. Em execução
  com limite de profundidade, o Guard bloqueia plano/spawn, mas mantém acesso ao
  quadro já registrado. Gerações antigas, inclusive checkpoint sem
  `tool_generation`, não recebem as novas tools. A geração imediatamente
  anterior é reconhecida pelo contrato `PreDelegationGeneration` e continua no
  fluxo legado.
- `subagent_plan` valida decisão e justificativa, limite de 32 nós, IDs,
  referências a tasks do pai, dependências, ciclos, texto e escopos relativos ao
  workspace antes de persistir. Uma revisão completa usa CAS. Tentativas
  registradas, decisões e nós com trabalho não podem ser removidos nem
  reatribuídos sob o mesmo ID.
- O scheduler seleciona em ordem estável nós filhos prontos após aceite de todas
  as dependências, até `MaxConcurrent`. Escopos vazios conflitam com todos;
  leituras compatíveis coexistem; escritas e ancestrais sobrepostos conflitam.
  A intenção e o ID do filho são persistidos antes de spawn. A chave de admissão
  não muda quando a revisão do plano muda. Spawn avulso usa o mesmo plano e
  rejeita reutilização da chave com payload diferente.
- `subagent_review` registra aceite com evidência ou rejeição com motivo, ligados
  ao `ChildID` e à tentativa atual por CAS. Somente o aceite libera dependentes.
  O hook de conclusão pede uma decisão estruturada, mantém o pai produtivo,
  espera filhos cedendo o slot e não deixa completar com nós pendentes ou sem
  revisão. A escolha local trivial não cria filhos.
- O Guard aplica o modo efetivo por execução, geração, perfil e política nas
  tools anunciadas e chamadas diretas. Revalida paths de ferramentas de
  workspace contra o escopo da atribuição. Ferramentas com efeito de path
  desconhecido falham fechadas quando há escopo restrito. O lock de efeitos
  permite leituras compatíveis e ordena conflitos path-aware; a fila de mutação
  existente segue serializando todas as mutações, inclusive escritas disjuntas,
  para preservar o contrato 01–03. Shell e efeitos incertos também ficam
  serializados.
- Prompt orienta decisão local/delegada, DAG, escopos, trabalho paralelo do pai e
  aceite explícito. `subagent_plan` e `subagent_review` são tools internas de
  coordenação, sem fluxo de aprovação de efeito externo. A composição declara a
  configuração de delegação como dependência de execution-state/inspection.

## Evidência executada

- Testes direcionados de execution, configuration e core para DAG, ciclo,
  escopos, aceite, geração legada, registro do board e provider roteirizado —
  passaram antes de a frente 07/08 adicionar o teste core incompleto descrito
  abaixo. Incluíram:
  `TestDelegationPlanRunsIndependentNodesReviewsBeforeDependentAndKeepsParentProductive`
  (barreira prova A/B simultâneos, pai produtivo e C somente após revisão),
  `TestDelegationPlanDrainsDependenciesWithOneWorkerSlot`, decisão local,
  rejeição de ciclo sem admissão parcial, referência de task inválida e reuso de
  chave avulsa com payload divergente.
- `rtk proxy env GOWORK=off CGO_ENABLED=0 go test -tags feature_lsp,feature_wasm_ext ./internal/modules/execution ./internal/modules/configuration -run 'Test(Child|Board|Delegation|Guard|Approval|RegisterBoard|WorkRegistersBoardOnly|EffectiveLegacyMode|ValidateDelegationPlan|InvalidDelegation|CommittedDelegationNode|AdHocSpawn|GuardedEffects|GuardedReadPairs|ObservePlan|DelegationReview)' -count=1 -timeout=180s` — passou no estado final do estágio 04.
- `rtk proxy env GOWORK=off CGO_ENABLED=1 go test -race -tags feature_lsp,feature_wasm_ext ./internal/modules/execution -run 'Test(GuardedEffectsAllowDisjointWritesAndOrderOverlaps|GuardedReadPairsCanShareAPath|Delegation)' -count=1 -timeout=180s` — passou.
- `rtk proxy env GOWORK=off CGO_ENABLED=0 go build -tags feature_lsp,feature_wasm_ext ./internal/core` — passou no estado atual; compila o core de produção.
- `rtk proxy git diff --check` e `gofmt -d` nos arquivos do estágio 04 — passaram.
- Uma execução ampliada anterior encontrou `TestLegacyDelegationFixtureCanBeInspected` falhando porque `safeInspectedChild` em `sessions.go` limpa `LegacyResult`, enquanto o fixture 01–03 espera esse campo intacto. `sessions.go` está em edição compartilhada e ficou intocado nesta etapa.
- A tentativa mais recente de repetir testes core foi bloqueada na compilação por
  `internal/core/subagent_integration_stage78_test.go`, que contém retornos
  múltiplos usados como valor único e referência a `sql` sem import. Não alterei
  esse arquivo compartilhado. Os testes core roteirizados tinham passado antes
  de esse arquivo aparecer; por isso a suíte core precisa ser repetida após a
  frente 07/08 reparar a compilação.

Não executei `make check`, `make lint`, `make matrix`, `make inventory`, smoke
CLI ou testes live nesta etapa; a validação solicitada foi direcionada e offline.

## Contratos e pontos pendentes para 07/08

- Etapa 05: a chamada de `(*Work).RegisterBoard(registry)` já fica no `Work.Register`
  por padrão. ACL, identidade de membro e persistência CAS continuam sob o
  dono do quadro; o Guard esconde essas tools em gerações antigas.
- Etapa 06: assinatura e comportamento público de `SpawnIdempotent`/`Wait` não
  mudaram nesta etapa. O scheduler grava intenção com ID estável antes do spawn;
  07/08 ainda precisa testar a reconciliação combinada com revisão/aceite após
  interrupção.
- A fila atual é deliberadamente conservadora: todas as mutações continuam
  serializadas mesmo quando paths são disjuntos. A integração pode avaliar uma
  fila por path sem quebrar o teste/contrato anterior de escritas serializadas.
- Retenção quando o quadro atinge 1 MiB, prova multi-processo do board,
  retomada agregada de árvore e disponibilização por padrão continuam nos relatórios das
  etapas 05/06 e devem ser validados conjuntamente em 07/08.
- Repetir os testes core roteirizados e resolver a divergência entre inspeção
  sanitizada de filho e o contrato do fixture legado antes do gate integrado.

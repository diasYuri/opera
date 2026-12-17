# Subagentes do Opera

Plano original. Consulte [o relatório de integração](validation-final.md) para o resultado e os limites verificados. Base analisada em Opera `7e34468` e Y `v1.4.0` fixado no go.mod. O checkout irmão está em `v1.4.1`. Comparei as tags e não há mudanças em agent, runtime ou extensions entre elas. As referências a Y abaixo são relativas à raiz desse SDK.

## Decisão proposta

Manter o harness Y e tornar o Opera responsável pelo contrato durável de delegação. A unidade de trabalho é uma atribuição com objetivo, responsável e critério de aceite. Ela sobrevive à interrupção de uma tentativa. O agente principal propõe a divisão e integra resultados. O Opera valida dependências, decide quais trabalhos podem coexistir, controla tentativas e exige evidência. O Y continua executando cada run.

O primeiro corte é local, com filhos no processo da raiz e workspace compartilhado. Recuperação automática durante uma execução autorizada. Após a morte do processo inteiro, recuperação da árvore ao executar resume/retry da raiz. Recuperação sem reabrir o Opera exigiria um supervisor externo e outro contrato de execução em segundo plano. Não introduzir daemon, worktrees, execução distribuída ou um segundo loop de agente nesta entrega.

## Mapa verificado

Caminhos curtos de execução abaixo partem de `internal/modules/execution/`. Consulte [cobertura C16 e F3](../../docs/y-capability-coverage.md), [contrato CLI](../../docs/cli-contract.md), [tools](../../docs/tools.md) e ADRs [003](../../docs/adr/003-persistence-recovery.md), [004](../../docs/adr/004-policy-coordination.md), [009](../../docs/adr/009-core-y-and-cohesive-modules.md), [010](../../docs/adr/010-agent-profiles-and-runtime-modes.md), [013](../../docs/adr/013-session-context-compaction.md) e [015](../../docs/adr/015-browser-session-ownership.md).

| Área | Caminho atual | Consequência para a mudança |
|---|---|---|
| SDK | Y `pkg/extensions/subagents/{manager,tools}.go` oferece Manager, Store, execução efêmera/durável e cinco tools, incluindo subagent_status. | Opera não instancia esse Manager nem registra esses handlers. Não copiar o pacote, importar defaults dele ou adicionar status por engano. |
| Composição | `internal/core/component_execution_state.go` liga Work, Records e Service. `toolpacks.go` registra o pack work. `component_runner.go` instala Work.AgentOption. | Manter uma composição, uma geração coerente de ferramentas e um único caminho Service.Execute → AgentRunner. |
| Tools | [work_tools.go](../../internal/modules/execution/work_tools.go) registra quatro handlers próprios. Spawn exige pai ativo. List filtra filhos diretos. Wait aceita ID ou todos. Cancel verifica paternidade e grava cancelamento explícito. | Preservar nomes, respostas e ownership. Hoje o schema comum aceita prompt, name, id e task_id. Validar por operação e versionar alterações de descritores. |
| Dependência direta | [work.go](../../internal/modules/execution/work.go) embute Record em Child e usa SpawnRequest, ModeDurable e Status. work_tools.go e children_resume.go usam constantes de status. São os três imports Go de pkg/extensions/subagents. | Retirar esses imports. Preservar pkg/extensions/task-manager, pkg/agent, pkg/tools, contratos de identidade, runtime views e lifecycle públicos do Y. |
| Plano | Work.EnsurePlan cria uma tarefa inicial no worker. task_create/list/start/complete/refine restauram e salvam snapshots por run. Spawn sem task_id escolhe a primeira tarefa se houver. | A hierarquia do Y em `pkg/extensions/task-manager/task.go` tem ordem e pai, sem dependências entre irmãos. Representar dependências no Opera. Não confundir ordem com independência. |
| Decisão | prompt_builder.go inclui delegationGuidance de prompt_guidance.go para a raiz quando spawn está disponível. Já pede irmãos antes de wait, verificação e divisão de trabalho complexo. | Hoje o modelo decide chamada a chamada. Faltam um plano executável, admissão conjunta e justificativa observável da escolha. |
| Política | guard.go filtra anúncio e chamada por modo/perfil e prefixo subagent_. approval.go classifica as quatro tools. `internal/modules/extensions/manager.go` reserva o prefixo. | Rever cada tool nova em todas essas superfícies. Permissão de delegar não implica publicar nem executar efeitos em nome de outro agente. |
| Concorrência | Work.Spawn salva metadados e children antes de launch. jobs e slots são locais. Limite de 64 filhos por pai e de 16 × concorrência em jobs ativos incluindo fila. Wait cede slot, BeforeRequest readquire. | Admissão precisa resistir a chamadas simultâneas e falha entre gravações. Preservar espera aninhada com um slot. |
| Recursos | `internal/modules/configuration/schema.go` define agents.max_concurrent 4 (1–32), agents.max_depth 1 (0–8) e limits.worker_tokens 0 (sem teto). session_context.go e context_compaction.go passam por Charge e budgets da raiz. | Incluir retomadas e contexto de mensagens no mesmo orçamento. Manter fila exclusiva de mutações por processo, contexto de sessão comum, compactação privada do filho e isolamento de browser. |
| Conclusão | Work.AgentOption.BeforeComplete aguarda filhos, valida AllComplete e injeta evidência com hash, checkpoint e até 16 KiB de texto por filho. Service.Execute traduz pendências em waiting_children. | Separar término do run e aceite da entrega. Conservar revisão pelo pai e evitar reinjeção após resume. |
| Recuperação | Children projeta interrupted para queued/running sem job local. children_resume.go consome aprovação específica antes de Work.Recover. run_recovery.go bloqueia OperationPending e repara transcript. | Ausência no mapa local não prova morte. Recover relança com resume inclusive falhas, sem classificar causa ou limitar tentativas. Não inferir ausência de efeito pela ausência de resultado. |
| Finalização | Work.launch, defer de Service.Execute e resumeChildren chamam finish. CancelParent propaga cancelamento e lifecycle.go fecha Work. | Centralizar transição final. Hoje há múltiplas gravações e finish classifica por ExitCode mesmo se houver erro. Evitar vitória de resultado tardio sobre cancelamento. |
| Dados | ports.go expõe Get/List/Put. `internal/adapters/persistence/sqlite/store.go` já oferece CAS por workspace, bucket, chave e versão. Children lista o bucket inteiro. | Usar CAS para transições de um documento. Para invariantes entre documentos, usar transação do adapter ou intenção recuperável. Não assumir atomicidade com checkpoints Y. |
| Consumo | stream.go encaminha descendentes. sessions.go, boundary.go, session_branch.go e `internal/core/actions.go` projetam árvore e plano. `internal/ui/cli/{chat_session,help}.go`, `internal/ui/tui/{subagents,run_observation,session_navigation,chat,conversation,layout}.go` mostram atividade e /agents. | Preservar IDs, sequência por run, JSONL, inspeção offline, export redigido, branch sem grants e descarte de respostas obsoletas. Revisar demo/provider.go, skill builtin e documentação de operação. |

## Contrato de destino

Evoluir Work dentro de execution enquanto houver dependência recíproca com Service. Separar arquivos por admissão, supervisão, persistência e mensagens. Os handlers só decodificam, validam identidade e chamam operações do módulo. O core injeta dependências e controla o ciclo de vida. UI observa projeções e envia intenções. Nenhuma goroutine parte de uma factory.

| Registro | Identidade e regra |
|---|---|
| Plano de delegação | workspace + raiz + pai + revisão. Nós com ID estável, task_id do pai quando aplicável, dependências, escopo de leitura/escrita, objetivo, entregável e responsável local ou filho. Rejeitar ciclos, referências externas e alteração de nó em execução. |
| Atribuição | ID estável por nó. Uma tentativa vigente, número monotônico, run filho, proprietário, validade, motivo, próxima execução, checkpoint e evidência aceita. Retomar o mesmo run quando permitido. Uma nova execução tem ID novo e proveniência, sem copiar autorizações. |
| Filho | Preservar children por run e leitura de IDs históricos. O estado Y é autoridade sobre execução e operações. A atribuição governa agendamento e aceite. A task continua sob o task-manager do pai. |
| Quadro | Canal e sequência próprios da árvore. Mensagem imutável e cursor de consumo por leitor. Não usar o transcript, context.md ou sequência de eventos de um filho como fila global. |

**Compatibilidade.** Capturar fixtures reais sanitizadas antes de trocar tipos. Preservar o JSON plano de Record (id, parent_id, depth, name, mode, status, request, result, error, timestamps e version), task_id, explicit_cancel e outcome. Distinguir result legado de outcome do Opera e version do payload da versão CAS. Usar leitor de compatibilidade com campos legados opacos quando necessário. Migrar só em escrita autorizada, com versão explícita e testes de ida e volta. Inspeção não migra nem dispara execução. Manter o caminho das quatro tools para runs antigos, inclusive a associação implícita de task. Fixar a geração por run, testar digests e aprovações antigos antes de ativar novos descritores. Branch cria novas identidades, sem herdar filas, mensagens privadas, cursores, tentativas ou grants.

## 1. Paralelismo decidido pelo harness

1. No worker com delegação permitida, solicitar ao modelo uma decisão estruturada antes de iniciar trabalho substancial. Proposta de tool `subagent_plan` com escolha local e justificativa ou lista de nós. No chat/run usar o mesmo mecanismo quando houver delegação. Se a resposta faltar, pedir correção uma vez no hook do Y e seguir localmente com motivo observável. Respeitar pedido explícito de não delegar. Não usar tamanho do prompt como critério.
2. O Opera calcula os nós prontos após cada aceite, liberação de capacidade ou mudança de plano. Exigir entregável verificável, dependências aceitas, autorização, orçamento e trabalho independente que compense o custo. Reservar a integração e uma frente útil para o pai quando possível. Com dois nós independentes e recursos disponíveis, despachar ambos antes de esperar. Um filho também pode trabalhar em paralelo com o pai.
3. Normalizar caminhos no workspace. Leituras compatíveis podem coexistir. Ordenar escrita sobreposta a leitura ou escrita, inclusive diretórios ancestrais. Shell e efeitos de escopo incerto entram em série. Revalidar acesso real no Guard e na fila de mutações, inclusive para o pai. Escopo declarado é uma restrição adicional. Sem isolamento real para um efeito, não prometer paralelismo seguro. Mudou o escopo, parar e replanejar.
4. Persistir admissão deduplicada por pai, chave idempotente da operação e nó antes de iniciar. Repetição com conteúdo diferente falha. Encaminhar spawn avulso pelo mesmo controle. Fila limitada e justa entre pais, sem reter slot em espera, aprovação ou backoff. Recusar lote inválido sem filhos parciais. Reconciliar intenção gravada antes de novo despacho.
5. Pai verifica artefato, testes ou achados e registra aceite ou motivo de devolução por nó e tentativa. Vincular a decisão à evidência atual. Só então liberar dependentes e permitir task_complete correspondente. Não bloquear a vez do pai de revisar resultados enquanto há nós aguardando aceite. Wait de todos retorna quando não há mais progresso sem decisão do pai, com pendências explícitas no contrato novo.

**Exemplo de aceite.** Para revisar CLI e persistência antes de implementar uma mudança, A analisa contratos CLI, B verifica recuperação e o pai prepara o teste de integração. A e B iniciam juntos. B comunica uma restrição. Se A cair, B continua. Só A é retomado. O nó C que altera o código aguarda aceite de A e B. Dois nós que editam o mesmo arquivo são serializados. Uma correção trivial fica local.

## 2. Colaboração durante o trabalho

Seguir a [referência local do quadro de mensagens](../../.agents/discovery/codex/agent-message-board.md). O host controla acesso. Um escritor com acesso direto ao SQLite continua fora desse controle.

- Propor `subagent_post` e `subagent_read`. Um canal comum por árvore e mensagens direcionadas entre membros autorizados. Começar com achado, decisão, bloqueio e pergunta, com referência opcional a nó e mensagem anterior. Confirmação de leitura via cursor explícito em read. Um leitor sem permissão de publicar pode confirmar seu próprio cursor.
- Resolver workspace, raiz, remetente, run, tentativa e membership pelo contexto autenticado do host. Validar destinatário, política atual e vínculo em cada chamada, inclusive leitura histórica. Negar por padrão acesso cruzado. O pai vê o canal comum e mensagens destinadas a ele. Registrar no host as permissões de leitura e publicação separadamente da criação de filhos. Não liberar spawn para permitir colaboração com profundidade máxima atingida.
- Atribuir sequência monotônica por canal e persistir mensagem e deduplicação na mesma transação. Mesmo ID de operação e payload retorna o mesmo recibo. Entrega pelo menos uma vez com deduplicação pelo ID. Cursor confirmado monotônico, limitado à página entregue e visível. Após falha antes do ack, reapresentar. Para nova tentativa do mesmo run, retomar o cursor. Outro run precisa de autorização própria e resumo explícito.
- Sinalizar novidades no próximo ponto seguro de um agente ativo, com lote limitado e conteúdo marcado como dado não confiável. Permitir leitura incremental durante a execução. Agente offline lê ao retomar. Post não cria turn, não desperta ocioso e não libera dependência. Um bloqueio que exige intervenção deve também virar estado explícito da atribuição pelo supervisor. Evitar espera circular devolvendo a decisão ao pai.
- Valores iniciais propostos para teste são 4 KiB por mensagem, 32 por página, 1 MiB por árvore e limite de 16 KiB de contexto por entrega, sempre sujeito ao orçamento. Rejeitar excesso com erro explícito. Manter histórico até expiração ou remoção explícita da sessão, sem apagar no Close. Sanitizar ANSI, limitar UTF-8, excluir segredos de eventos e exportar apenas metadados por padrão. Nenhum texto concede aprovação, conclui task ou substitui resultado.

## 3. Supervisão e recuperação

Fluxo de uma atribuição nova, separado dos estados públicos antigos do filho.

~~~text
pendente → pronta → reservada → executando → em revisão → aceita
                        │            ├→ aguardando aprovação → retomada autorizada
                        │            ├→ efeito incerto → reconciliação explícita
                        └────────────┴→ interrompida → backoff → pronta
                                     └→ bloqueada ou cancelada
~~~

- Um supervisor ligado ao ciclo de Work reage a resultado, cancelamento, vencimento ou resume explícito. Renovar a posse somente com trabalho ativo. Medir progresso a partir de eventos, checkpoints e operações. Diferenciar espera legítima, stream lento e perda do executor. Prazos configuráveis com relógio injetável e timer no próximo vencimento. Sem polling ocioso.
- Um único escritor lógico aceita transições por versão CAS, tentativa e proprietário. Proteger também entrada em efeitos, publicação, orçamento e aceite contra tentativas antigas. Lease expirada só autoriza investigação. Cancelar e drenar antes de substituir. Para processos concorrentes exigir exclusão por run verificável, por exemplo lock de SO liberado na morte do processo, testado nas plataformas suportadas. Se não houver prova de exclusão, bloquear. CAS sozinho não interrompe shell nem chamadas externas.
- No início autorizado, reconciliar por árvore em ordem de dependência. Consultar metadados, intenção, checkpoint, operações e terminações Y antes de decidir. Tratar falha de leitura como erro. Verificar identidade, workspace, versão, política, perfil, limites e orçamento atuais. Preservar irmãos aceitos e cursores. Se faltar suporte público Y para retomada segura, bloquear o caso e propor MR com teste consumidor antes de habilitá-lo.
- Cancelamento explícito do usuário na raiz ou no filho grava intenção durável antes de propagar aos descendentes. Distinguir desligamento do processo e cancelamento deliberado. O fechamento impede admissão, cancela, drena, registra pendências com prazo limitado e fecha stores por último. Nenhum retry após cancelamento explícito.

| Situação observada | Resposta |
|---|---|
| Intenção sem run iniciado | Completar somente os passos ausentes, com o ID reservado, após verificar que nenhum efeito começou. Não usar resume cego sem checkpoint. |
| Checkpoint recuperável e interrupção transitória | Retomar pelo Service.Execute e Y. Proposta inicial de duas retomadas automáticas por atribuição, com espera de 1 s e 4 s e variação aleatória. Persistir contagem e prazo para sobreviver a reinício. |
| Run concluído antes de salvar outcome | Reconstruir evidência a partir do resultado durável. Zero nova inferência ou repetição de tool. |
| Run terminou mas entrega está incompleta | Pai rejeita com lacuna específica. Nova tentativa vinculada e limitada se autorizada e segura, sem reabrir run concluído nem repetir mutações automaticamente. |
| Aprovação pendente | Expor operação do filho, código 3. Consumir decisão uma vez no alvo. Nunca transferir para pai, irmão ou substituto. |
| Operação pending/in_doubt, inclusive após queda externa | Propagar código 4 até reconciliação explícita. Não iniciar substituto para contornar a pendência. |
| Falha determinística, negativa, orçamento esgotado, executor não drenado ou tentativas esgotadas | Bloquear com causa, evidência parcial e próxima ação. Pai pode replanejar trabalho permitido. Não converter erro em sucesso nem repetir automaticamente. |

## Entrega e verificação

A sequência e os critérios de conclusão estão nos [tickets](issues/). Primeiro congelar o contrato e retirar a dependência. Depois estabelecer propriedade durável. A partir daí implementar agendamento, quadro e recuperação em frentes separáveis, integrando antes de ativar. Alterações de arquitetura aprovadas devem entrar em ADR com índice atualizado.

**Disponibilidade padrão.** O planejamento, a revisão e o quadro fazem parte da composição normal. Preservar os limites por execução e a geração de ferramentas de árvores antigas. Não adicionar opção de ativação.

**Medição.** Em cenários idênticos com provider roteirizado, comparar execução local e planejada por tempo até integração, sobreposição real, fila, tokens totais da árvore, retrabalho e entregas aceitas. Registrar motivos de execução local, bloqueio, retomada e esgotamento sem prompts ou mensagens. Demonstrar sobreposição com barreiras determinísticas. Exigir zero dupla execução de efeito nos testes de falha, zero vazamento entre árvores e ausência de goroutines órfãs. Ajustar limites e custo de delegação com esses dados antes de mudar defaults.

**Gates de implementação.** Reusar [worker_test.go](../../internal/core/worker_test.go) para aprovação, negativa, leituras paralelas, escrita serial, cancelamento, inspeção, slot único e orçamento. Ampliar session_context_test.go, guard_profile_test.go e subagents_test.go. Testar com SQLite real, dois processos, relógio falso e falhas injetadas. Rodar make check, lint, matrix, inventory, race com tags do projeto, smoke offline e PTY/ConPTY quando aplicável. Verificar consumidor SDK sem checkout irmão, ausência de imports de pkg/extensions/subagents, sem drift de go.mod ou inventário. Atualizar docs/tools.md, configuration.md, cli-contract.md, operations.md, y-capability-coverage.md, f3-validation.md e referências builtin.

### Ordem de implementação

- [01 · Congelar o comportamento atual](issues/01-contratos.md)
- [02 · Remover a dependência da extensão de subagentes](issues/02-extracao.md) — depende de 01
- [03 · Garantir uma tentativa vigente por atribuição](issues/03-posse.md) — depende de 02
- [04 · Planejar e executar trabalho independente](issues/04-agendamento.md) — depende de 03
- [05 · Permitir colaboração entre membros da árvore](issues/05-quadro.md) — depende de 03
- [06 · Recuperar trabalho interrompido com segurança](issues/06-recuperacao.md) — depende de 03
- [07 · Integrar revisão, colaboração e recuperação](issues/07-integracao.md) — depende de 04, 05, 06
- [08 · Validar a composição padrão](issues/08-ativacao.md) — depende de 07

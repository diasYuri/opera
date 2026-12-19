# Supervisão e recuperação de subagentes do Opera

Status: ready-for-agent

## Problem Statement

Ao delegar partes de uma revisão, o usuário espera que o agente principal consiga integrar os resultados, corrigir entregas inadequadas e continuar quando um filho falha. No incidente analisado, os dois filhos responderam com recusas sobre eleições a atribuições de revisão de código. Seus runs terminaram com código zero e o pai rejeitou as duas entregas. Depois do replanejamento, a listagem ainda mostrava os filhos como concluídos, novas revisões dos nós arquivados recebiam um erro sobre o vínculo com o pai e a execução local exigia outro plano. Quando o pai rejeitou uma atribuição local, perdeu o escopo de leitura correspondente e teve uma consulta Git de integração recusada. O run terminou ao alcançar o limite de 64 turnos vigente naquela execução.

Em uma reprodução separada, a falha definitiva de um filho encerrou o pai antes que ele pudesse replanejar. A origem da referência a eleições permanece indeterminada. O bloqueio da recuperação e a divergência de estados foram reproduzidos offline.

## Solution

Manter a delegação local e tornar a recuperação parte do contrato de supervisão. O Opera apresenta, para cada atribuição, a tentativa vigente, o estado do run, o estado da entrega e as ações válidas. O pai avalia evidências, aceita entregas e decide entre solicitar correção, tentar novamente ou assumir a atribuição. O runtime valida e persiste essas decisões, libera dependências após aceite e informa bloqueios de forma acionável. O pai consegue supervisionar o workspace dentro da autoridade concedida ao seu run, inclusive durante o replanejamento.

O modelo, a CLI, a TUI e o Context Mode consultam a mesma projeção do estado durável, com os detalhes permitidos para cada superfície. Um filho pode encerrar seu run normalmente e produzir uma entrega rejeitada. O histórico preserva os dois fatos e continua disponível depois de uma retomada ou compactação.

## User Stories

1. Como usuário, quero delegar partes independentes da tarefa para aproveitar a concorrência disponível.
2. Como usuário, quero que o agente principal avance na integração enquanto os filhos executam suas atribuições para reduzir o tempo até a entrega.
3. Como usuário, quero que uma tarefa simples possa ser resolvida localmente para evitar o custo de uma delegação desnecessária.
4. Como agente principal, quero submeter atribuições com dependências e escopos explícitos para que o Opera valide o plano antes de admitir filhos.
5. Como agente principal, quero receber um erro acionável para um plano inválido e poder corrigi-lo antes que algum filho daquele plano comece.
6. Como agente principal, quero que uma atribuição dependente só comece após o aceite de suas dependências para trabalhar com evidências revisadas.
7. Como agente principal, quero que a listagem relacione tarefa, atribuição, tentativa e run para identificar qual entrega posso revisar.
8. Como usuário, quero distinguir um run encerrado de uma entrega aceita para avaliar se a delegação produziu trabalho aproveitável.
9. Como agente principal, quero reconhecer entregas parciais, bloqueios e recusas para decidir como recuperar a atribuição.
10. Como agente principal, quero aceitar uma revisão que encontrou zero problemas quando ela apresenta evidência suficiente para sustentar essa conclusão.
11. Como agente principal, quero revisar uma tentativa específica para impedir que uma resposta atrasada seja integrada por engano.
12. Como agente principal, quero registrar por que rejeitei uma entrega para preservar a decisão e orientar a correção.
13. Como agente principal, quero que repetir a mesma revisão produza o mesmo resultado para me recuperar de uma resposta de ferramenta perdida.
14. Como agente principal, quero que uma referência obsoleta aponte para a tentativa vigente para continuar o trabalho sem reconstruir o plano.
15. Como usuário, quero consultar o histórico de entregas rejeitadas para entender o replanejamento e ver o que foi aceito na síntese final.
16. Como agente principal, quero solicitar uma correção vinculada à atribuição original para que o filho receba a lacuna que precisa resolver.
17. Como agente principal, quero iniciar uma nova tentativa autorizada para recuperar uma entrega inadequada com um brief corrigido.
18. Como agente principal, quero assumir uma atribuição em uma operação para continuar o trabalho com a identidade, o motivo e o histórico preservados.
19. Como agente principal, quero encerrar uma atribuição opcional com motivo explícito para resolver suas dependências sem registrar um aceite fictício.
20. Como agente principal, quero voltar a decidir após uma falha definitiva do filho para escolher entre assumir, replanejar ou informar o bloqueio.
21. Como usuário, quero que uma interrupção transitória recuperável possa retomar pelo checkpoint dentro dos limites vigentes para preservar trabalho concluído.
22. Como usuário, quero que cancelar um filho ou a raiz encerre o trabalho aplicável para interromper novos efeitos e preservar a trilha de auditoria.
23. Como usuário, quero aprovar uma operação no run que a solicitou para controlar exatamente qual efeito autorizo.
24. Como usuário, quero que um efeito incerto permaneça bloqueado até a reconciliação para evitar efeitos duplicados.
25. Como usuário, quero retomar a árvore após uma queda do processo para continuar de um estado durável coerente.
26. Como agente principal, quero aguardar filhos ativos sem repetir consultas para que a espera preserve capacidade e orçamento.
27. Como usuário, quero receber uma ação válida quando revisões obsoletas ou replanejamentos equivalentes se repetem para recuperar a execução.
28. Como usuário, quero que uma tarefa longa com progresso verificável continue mesmo quando leva vários turnos para produzir uma entrega.
29. Como agente principal, quero ler os contratos e diffs necessários para integração dentro do escopo autorizado do meu run, inclusive depois de rejeitar uma atribuição.
30. Como usuário, quero que o Opera coordene escritas concorrentes do pai e dos filhos para evitar conflitos de integração.
31. Como usuário, quero que cada filho opere sob o perfil, as permissões e os limites de contexto da sua atribuição para controlar os efeitos da delegação.
32. Como subagente, quero receber o objetivo relevante, o critério de aceite e as evidências autorizadas para entender o que devo entregar.
33. Como subagente, quero compartilhar achados e bloqueios pelo quadro da árvore para colaborar dentro das permissões de leitura e publicação.
34. Como usuário, quero que a sessão de navegador e o contexto privado de cada filho fiquem isolados para controlar o acesso ao meu histórico e dados de navegação.
35. Como agente principal, quero recuperar o estado atual da delegação depois da compactação para saber quais tentativas ainda posso revisar.
36. Como usuário, quero obter estados consistentes na CLI, na TUI e na conversa para acompanhar a mesma execução pelas interfaces de que preciso.
37. Como usuário, quero que a TUI indique o resultado e a ação disponível por texto, com navegação por teclado, para entender o estado sem depender de cor ou movimento.
38. Como usuário, quero inspecionar e exportar os metadados da árvore sem iniciar execuções para diagnosticar sessões com segurança.
39. Como usuário, quero retomar checkpoints compatíveis com a geração original de ferramentas e aprovações para preservar trabalho anterior a uma atualização.
40. Como mantenedor, quero distinguir uma recusa sinalizada pelo provider de uma resposta textual irrelevante para investigar a fronteira em que o incidente surgiu.
41. Como mantenedor, quero reconstruir a admissão, execução, revisão e recuperação com eventos sanitizados para investigar falhas sem expor prompts ou credenciais.
42. Como mantenedor, quero comparar custo, tempo, sobreposição e taxa de aceite entre execução local e delegada em cenários equivalentes para orientar futuras decisões sobre quando delegar.

## Implementation Decisions

- **Responsabilidades.** O runner público do Y continua dono da execução, dos turns, dos checkpoints e das operações. O core compõe o runtime e registra o lifecycle. Work, no módulo de execução, concentra o planejamento, a admissão, as transições de supervisão e a recuperação. Adapters mantêm seus efeitos e protocolos próprios. A CLI e a TUI consomem operações e projeções do módulo.
- **Identidade e histórico.** Distinguir tarefa durável, atribuição lógica, revisão do plano, tentativa, run e decisão de revisão. Uma correção da mesma atribuição preserva a identidade lógica e registra uma nova tentativa quando redistribui ou transfere trabalho. A retomada do mesmo run segue a semântica do Y e preserva a identidade das operações já registradas. A revisão verifica a tentativa vigente. Uma revisão repetida é idempotente, e uma revisão desatualizada retorna a referência atual. Resultados tardios ficam no histórico e jamais substituem a tentativa vigente.
- **Evolução do ADR 016.** O ADR atual exige um novo ID de nó após a rejeição. A proposta preserva uma identidade lógica de atribuição através das tentativas e permite que o próprio host registre a substituição ou transferência. Registrar essa mudança no ADR ao implementar. Preservar os IDs já persistidos e sua resolução pela geração legada, inclusive quando um nó está arquivado. O ID de um run continua identificando somente aquela execução.
- **Estado e concorrência.** Representar o estado do run e o estado da entrega em campos próprios. Validar grafo, dependências, capacidade, profundidade e conflitos antes da admissão. Garantir uma tentativa vigente com CAS, identidade de posse e exclusão de processo onde aplicável. Operações que atravessam registros usam uma transação ou uma intenção recuperável. Admitir dependentes após aceite explícito. Ao abandonar trabalho opcional, reavaliar os dependentes e registrar o motivo do bloqueio ou da revisão do plano.
- **Ações de supervisão.** Usar a projeção para informar a revisão do plano, a tentativa vigente, o estado do run, o estado da entrega, a evidência disponível e as próximas ações. Evoluir listagem e consulta de estado, espera, revisão, nova tentativa, transferência e cancelamento com contratos adequados a cada ação. Distinguir referência desconhecida, tentativa obsoleta, atribuição arquivada e conflito de revisão. Aplicar transferência e seus efeitos no plano em uma única transição lógica. Manter as permissões do quadro vinculadas à árvore e ao membro autenticado.
- **Recuperação.** Converter falha definitiva de filho em bloqueio acionável para o pai. Recuperar automaticamente apenas falhas transitórias confirmadas como recuperáveis pelo Y e pelo checkpoint, dentro dos limites do ADR 016. Um checkpoint concluído recompõe a evidência sem nova inferência. Cancelamento explícito impede retry automático. A retomada da raiz reconcilia a árvore após queda do processo. Aprovação pendente permanece vinculada ao run e à operação originais. Efeito `pending` ou `in_doubt` bloqueia retomada e substituição até reconciliação explícita.
- **Autorização e escopo.** A autoridade efetiva do pai decorre do seu modo, perfil, política, aprovações e, para um pai que também é filho, limites da atribuição superior. O estado de uma atribuição local não deve reduzir as leituras de supervisão já autorizadas para esse run. Escritas e efeitos passam pelo Guard, pelas aprovações aplicáveis e pela coordenação de concorrência. Atribuições de filhos delimitam o trabalho sem conceder autoridade adicional. Aplicar a semântica publicada pelo Y aos argumentos de caminhos das ferramentas Git, incluindo consultas com múltiplos caminhos.
- **Brief e entrega.** Enviar ao filho o objetivo relevante, o critério de aceite, as restrições, as instruções aplicáveis, as ferramentas disponíveis e as evidências aceitas necessárias. Usar por padrão um resumo delimitado e autorizado, dentro do orçamento da árvore. Acesso a segmentos da raiz exige a concessão explícita prevista no ADR 013. Contexto privado, dados de navegação e aprovações mantêm a identidade do run. Representar entrega produzida, parcial, bloqueada, recusada, inválida, falha técnica e cancelamento com evidências e próximos passos compatíveis com o caso. Combinar sinais estruturados do provider, validação do contrato e revisão do pai.
- **Espera e progresso.** Usar eventos e pontos seguros do Y para informar mudanças e aguardar filhos ativos. Detectar repetições sem progresso observável, incluindo o mesmo erro de ferramenta, revisão já registrada e replanejamento equivalente. Como parâmetros iniciais de teste, informar ações válidas após dois erros equivalentes consecutivos e exigir mudança de estratégia após três tentativas equivalentes sem avanço. Após duas entregas inválidas da mesma atribuição, apresentar a transferência como ação preferencial. Falha persistente termina de forma recuperável com diagnóstico. Pausas legítimas, aprovações pendentes e tarefas longas com avanços observáveis têm tratamento próprio.
- **Projeção e compactação.** Gerar a visão de supervisão a partir do estado durável e da revisão vigente. A compactação preserva decisões e recupera a visão atual, incluindo tarefas aceitas, tentativas obsoletas, bloqueios e ações disponíveis. Um filho arquivado continua identificado como histórico e fica fora dos resultados disponíveis para revisão e da síntese final. Cliques, teclado, export e consultas do modelo respeitam as fronteiras de autorização e redação de cada superfície.
- **Compatibilidade.** Versionar alterações de descritores, schemas e projeções quando afetarem consumidores. Manter a geração fixada pelos checkpoints compatíveis, a identidade de aprovações e o comportamento dos contratos legados, com migração ou leitura compatível para dados persistidos. Para uma geração incompatível, informar a necessidade da composição correspondente. Alterações nas instruções embarcadas devem considerar o digest da skill conforme o ADR 012.
- **Observabilidade.** Registrar localmente eventos sanitizados de revisão do plano, admissão, mudanças de estado, entrega, decisão, nova tentativa, transferência, bloqueio e conclusão. Correlacionar pelos IDs operacionais. Medir fila, duração, sobreposição, tokens, taxa de aceite, retrabalho, bloqueios e recuperação. Inspeção e export sanitizado operam sobre estado durável, preservando a privacidade de prompts, mensagens e credenciais.

## Testing Decisions

- Usar **Service.Execute com um provider roteirizado** como ponto principal de teste. Exercitar as ferramentas registradas pela composição real, observar respostas e projeções públicas e confirmar o efeito sobre dependências e sobre o trabalho do pai. Evitar asserções sobre helpers, ordem de gravações internas ou formato privado do banco. Os testes de trabalho independente, slot único, revisão e replanejamento e recuperação integrada com quadro de colaboração já demonstram esse caminho.
- Tornar o incidente um teste permanente. Dois filhos devolvem respostas inadequadas, o pai rejeita os dois resultados, um nó arquivado fica no histórico, uma revisão repetida ou obsoleta recebe resposta acionável e o pai assume o trabalho, lê os diffs autorizados e termina com a entrega integrada. Reproduzir também a falha técnica definitiva que impedia o pai de replanejar.
- Exercitar no mesmo ponto, com barreiras e relógio controlado onde necessário, filhos simultâneos, escritas conflitantes, integração durante execução de filhos, filhos aninhados com um slot, aprovação no alvo correto, cancelamento durante execução ou espera e repetição sem progresso. Demonstrar que espera por filho ativo e trabalho útil prolongado continuam disponíveis.
- Usar SQLite e os testes existentes de queda e retomada para as fronteiras duráveis. Cobrir falha após admissão, queda após efeito e antes do registro, indisponibilidade do store, reinício durante revisão ou após rejeição, retry concorrente, resultado atrasado e ausência de replay de efeito incerto. Reusar fixtures de gerações legadas, inclusive as de aprovação e de Context Mode.
- Capturar offline o request final na fronteira do adapter de assinatura e usar respostas roteirizadas. Verificar papéis e ordem de mensagens, brief, conteúdo relevante de skills, efeitos da compactação, resultados de ferramentas e sinais de recusa. Usar fixtures e dados sanitizados. O teste estabelece o que foi enviado e como o retorno foi interpretado, sem inferir a decisão interna do provider.
- Verificar compactação durante delegação e retomada sem depender do transcript textual. Cobrir isolamento de contexto privado, conservação de aceite e rejeição, atualização da revisão vigente e recuperação de evidência autorizada. Comparar os estados observáveis na ferramenta, na CLI e na TUI. Usar os testes existentes de projeção, foco e snapshots obsoletos para a camada de apresentação.
- Exercitar a correlação de chamadas e resultados na TUI, incluindo conclusão atrasada e atualização obsoleta. Preservar teclado, foco, resize, Unicode/ANSI, `NO_COLOR` vazio e acessibilidade. Validar PTY/ConPTY conforme o ambiente disponível.
- Validar com a toolchain fixada e os gates `make check`, `make lint`, `make matrix`, `make inventory`, testes com `-race` e smoke offline. Registrar skips, diferenças entre execução nativa e cross-compilação e falhas preexistentes. Para comparação de custo e tempo, reusar o ensaio sintético de execução local versus planejada com carga equivalente.

## Out of Scope

- Execução remota ou distribuída, daemon residente, criação de worktrees e um segundo loop de agentes.
- Mudança dos defaults de concorrência, profundidade ou orçamento sem dados que a justifiquem.
- Revisão automática por outro modelo como condição de aceite.
- Telemetria remota, acesso a histórico privado entre filhos e transferência de aprovações entre runs.
- Testes pagos ou live com providers. A investigação offline pode identificar uma falha de montagem ou interpretação do request, mas uma causa interna do provider pode exigir evidência adicional.

## Further Notes

- **Primeira entrega, P0.** Regressão permanente, transições e identidades, projeção canônica, listagem e revisão obsoleta, transferência para o pai, recuperação de falha, escopos de supervisão e proteção contra repetição sem progresso. A conclusão exige que o pai consiga completar o cenário do incidente sem aceitar as recusas.
- **Segunda entrega, P1.** Completar os contratos das ferramentas, brief e entrega estruturados, diagnóstico offline do provider, integração com Context Mode e superfícies de supervisão. Ampliar os testes de concorrência e compatibilidade à medida que cada contrato muda.
- **Terceira entrega, P2.** Consolidar eventos operacionais e medições. As decisões duradouras e a documentação de operação acompanham as mudanças de contrato em cada entrega.
- O teto de 64 turnos explica o encerramento do run observado. A detecção de falta de progresso cobre o ciclo de decisões que levou ao teto. No run inspecionado, as 91 chamadas iniciadas pelo pai possuíam eventos correspondentes de conclusão. O indicador visual `without result` requer verificação própria de correlação.
- A especificação original de subagentes e seus relatórios de validação registram a base desta evolução. Os ADRs 003, 004, 009, 010, 012, 013, 015 e 016 orientam persistência, autorização, composição, contexto, isolamento e compatibilidade.

# Trabalho profundo para agentes do Opera

Status: ready-for-agent

## Problem Statement

Ao pedir uma correção, investigação ou auditoria ampla, o usuário pode receber uma resposta plausível antes que o Opera resolva o problema. Um relatório de subagente pode ser aceito mesmo quando cobre apenas uma amostra do escopo solicitado. O usuário precisa saber quais obrigações foram verificadas e o que falta antes de confiar na conclusão.

## Solution

Um trabalho substancial só recebe conclusão verificada quando os requisitos
obrigatórios têm evidência pertinente e vigente. Isso vale para a raiz,
inclusive quando trabalha sem filhos, e para cada atribuição delegada. Quando
o trabalho travar, o usuário recebe o resultado aproveitável, as lacunas e
uma forma de continuar na mesma sessão.

O contrato mede propriedades observáveis da entrega. Quantidade de chamadas,
tempo, tokens e volume de texto servem para diagnosticar custo e progresso.
Eles não são critérios de qualidade. A confiança em uma conclusão técnica
continua dependendo do vínculo entre a afirmação e a evidência.

## User Stories

1. Como usuário, quero que pedidos substanciais ativem trabalho profundo, para que o Opera mantenha o escopo mesmo depois de decompor o pedido.
2. Como usuário, quero que pedidos pontuais mantenham um fluxo simples, para que eu obtenha respostas rápidas quando o trabalho for pequeno.
3. Como usuário, quero critérios verificáveis para os resultados que pedi, para que eu possa distinguir resolução de uma resposta plausível.
4. Como usuário, quero que replanejamentos preservem todas as obrigações vigentes, para que o Opera só altere meu escopo quando eu pedir.
5. Como usuário, quero um diagnóstico que confronte causas alternativas com as evidências, para que eu saiba o que explica o comportamento observado.
6. Como usuário, quero que uma correção seja exercitada pelo fluxo normal da aplicação, para que eu possa confiar no comportamento entregue.
7. Como usuário, quero a verificação do resultado integrado, para que falhas na combinação entre entregas apareçam antes da conclusão.
8. Como usuário, quero que uma verificação alternativa demonstre a propriedade original, para que uma limitação do ambiente não diminua a garantia acordada.
9. Como usuário, quero um resultado incompleto com as lacunas e o motivo, para que eu saiba o que ainda depende de trabalho ou acesso.
10. Como usuário, quero retomar da mesma sessão quando o bloqueio for resolvido, para que o Opera reaproveite as verificações que continuam válidas.
11. Como usuário, quero inspecionar separadamente o estado do run e o da entrega, para que eu entenda se o agente terminou de executar ou se o trabalho foi verificado.
12. Como agente principal, quero registrar os critérios com responsáveis e dependências, para que eu possa coordenar cada obrigação até a verificação.
13. Como agente principal, quero decompor uma obrigação preservando seu vínculo com os critérios derivados, para que eu possa repartir o esforço sem perder cobertura.
14. Como agente principal, quero distribuir fatias independentes a subagentes autorizados, para que cada um tenha um escopo e um resultado claros.
15. Como agente principal, quero conseguir executar critérios localmente quando não houver delegação autorizada, para que eu possa avançar com o mesmo contrato de evidência.
16. Como subagente, quero receber critérios, escopo e evidências autorizadas na atribuição, para que eu consiga entregar uma fatia verificável.
17. Como subagente, quero registrar progresso e lacunas em uma entrega parcial, para que a raiz aproveite o que já foi feito e corrija o restante.
18. Como agente principal, quero receber lacunas concretas quando tentar concluir cedo, para que eu saiba qual verificação ou trabalho fazer em seguida.
19. Como agente principal, quero vincular o aceite à tentativa vigente e à evidência atual, para que um resultado antigo ou uma alegação sem suporte não libere dependentes.
20. Como agente principal, quero corrigir, transferir ou replanejar atribuições bloqueadas, para que eu possa mudar de estratégia preservando aprovações e efeitos registrados.
21. Como usuário, quero que o Opera detecte repetições sem progresso tanto na conclusão quanto nas ferramentas, para que a sessão pare de forma recuperável quando a estratégia estiver esgotada.
22. Como usuário, quero que espera por aprovação e execução produtiva preservem seu estado próprio, para que tarefas demoradas possam avançar sem interrupções indevidas.
23. Como usuário, quero um inventário da árvore Git atual para a auditoria ampla, para que a revisão inclua mudanças locais e arquivos novos pertinentes.
24. Como usuário, quero cobertura medida pelos trechos efetivamente entregues ao agente, para que uma busca, leitura truncada ou chamada com falha não infle o resultado.
25. Como agente principal, quero revalidar apenas a cobertura afetada por mudanças no inventário, para que eu reaproveite os arquivos já verificados que continuam iguais.
26. Como usuário, quero uma auditoria que diferencie achados verificados, hipóteses e decisões documentadas, para que eu saiba quais achados merecem ação.
27. Como verificador independente, quero acesso autorizado à evidência e à versão vigente dos achados graves ou da implementação, para que eu possa confirmar ou contestar o resultado com base no contrato afetado.
28. Como usuário, quero revisão independente de mudanças em contratos públicos, persistência ou efeitos duráveis, para que problemas de integração ou recuperação cheguem a uma nova rodada de correção.
29. Como usuário, quero que checkpoints legados mantenham seu contrato original, para que eu possa retomar sessões existentes sem mudança retroativa nas regras.
30. Como mantenedor, quero inspecionar o progresso e as lacunas com dados sanitizados, para que eu possa diagnosticar a execução sem expor conteúdo sensível.

## Implementation Decisions

### Ativação e planejamento

1. Identificar pelo objetivo do usuário se o trabalho é substancial. Exemplos
   incluem auditoria de todo o repositório, investigação com causas concorrentes
   e mudanças que atravessam contratos ou componentes. O escopo solicitado deve
   sobreviver à divisão em subtarefas, à retomada e à compactação. O mecanismo
   de identificação fica sob teste com pedidos em linguagem natural, incluindo
   português. Evitar limiar de duração ou de número de arquivos como único
   sinal.
2. Registrar no plano durável o resultado esperado, critérios obrigatórios,
   método de verificação, dependências e responsável. Cada critério tem um
   identificador estável. A revisão do plano registra o motivo e mantém o
   histórico de critérios e evidências.
   Replanejar pode decompor critérios, redistribuir trabalho ou trocar o método
   de verificação. Toda obrigação do pedido continua representada por um
   critério ou pela união explícita de seus critérios derivados. O runtime
   rejeita revisões que removam, tornem opcionais ou aceitem antecipadamente
   obrigações vigentes. Uma mudança de escopo pedida pelo usuário fica
   registrada como nova instrução e revisão explícita.
3. Dividir trabalho amplo em atribuições pequenas, verificáveis e com escopo
   explícito. Cada critério pertence à raiz ou a uma atribuição. A raiz conserva
   a responsabilidade pela integração. Quando a política ou o orçamento
   limitar delegação, a raiz pode executar os critérios localmente dentro de sua
   autoridade.
4. Adaptar o contrato à tarefa. Pedidos de explicação breve e mudanças pequenas
   seguem o fluxo pontual. Em tarefas substanciais, distinguir os contratos
   abaixo.

| Tarefa | Critérios típicos |
| --- | --- |
| Diagnosticar | Identificar o comportamento esperado e o observado, rastrear a causa pelo caminho real e registrar evidência que sustente a hipótese e descarte alternativas relevantes |
| Corrigir ou implementar | Entregar pelo ponto de entrada normal, cobrir os fluxos afetados e demonstrar o resultado com os checks previstos, incluindo integração e compatibilidade quando aplicável |
| Auditar todo o repositório | Cobrir o inventário, justificar exclusões, classificar achados e verificar independentemente os de alta gravidade |

Um pedido limitado a diagnóstico pode terminar com a causa demonstrada.
Um pedido de correção exige que a mudança e a verificação façam parte da
entrega. Uma hipótese restante aparece como tal no resultado.

### Evidência e aceite

- Vincular evidência ao critério, ao run que a produziu, à tentativa vigente e
  à versão do artefato ou ambiente pertinente. Referenciar dados duráveis
  autorizados. Guardar o resultado necessário para inspeção sem duplicar
  conteúdo sensível. Marcas de progresso e projeções usam dados sanitizados.
- Um check executado informa a ação, seu resultado e a origem observável.
  A alegação de que o check passou, uma chamada que retornou erro ou um
  resultado anterior à mudança relevante deixa o critério em aberto.
  Quando o check original estiver indisponível, registrar a causa e a
  propriedade que ele deveria demonstrar. Aceitar evidência alternativa
  somente quando ela demonstrar a mesma propriedade com as precondições
  pertinentes. Exemplo: uma compilação cruzada demonstra que o alvo compila.
  Ela deixa em aberto a verificação de comportamento no terminal nativo.
- Evoluir o contrato estruturado de entrega para referenciar critérios,
  evidências, lacunas e achados classificados. Separar afirmações verificadas
  de hipóteses e limitações documentadas. Um resultado com zero achados pode
  ser aceito quando os critérios aplicáveis estiverem satisfeitos.
- A mesma regra protege a conclusão da raiz, `task_complete` e o aceite de
  filho. Uma descrição preenchida ou uma entrega com formato válido é
  insuficiente para baixar um critério obrigatório. O host valida a evidência
  estrutural disponível e o pai avalia sua relevância técnica. Dependentes só
  são liberados após o aceite da tentativa vigente.
- Antes da síntese final, a raiz verifica o resultado integrado. Entregas
  aceitas em isolamento podem falhar quando combinadas. A síntese identifica
  o resultado, as verificações decisivas e qualquer lacuna restante.
- Contratos públicos, persistência e efeitos duráveis exigem verificação
  independente da implementação. O autor não valida a própria entrega.
  O verificador examina o resultado integrado vigente, o contrato afetado e
  a evidência dos checks. Uma objeção procedente reabre os critérios afetados
  e requer nova verificação da correção antes da conclusão. Se essa revisão
  for inviável sob a configuração, política ou orçamento atual, a obrigação
  permanece aberta e retomável.

### Cobertura de auditoria

Conforme ADR 017, em Git o inventário inclui os arquivos de texto rastreados
e os novos arquivos não ignorados na árvore atual. Exclui binários, links
simbólicos e caminhos fora do workspace. A união das partições cobre todo o
inventário, com responsáveis explícitos e sem sobreposição no trabalho de
cobertura. Leituras para verificação independente podem consultar o mesmo
material.

A cobertura usa os trechos efetivamente entregues ao modelo, vinculados à
versão do arquivo. Listagem, busca, chamada com falha e uma faixa anunciada
antes do truncamento não satisfazem o critério. A ferramenta `read_file` do
SDK Y v1.4.0 tem limites que tornam seus metadados de linha insuficientes como
prova de leitura integral. A implementação precisa demonstrar a leitura
paginada pela API publicada ou registrar a lacuna de capacidade e introduzir
uma ferramenta autorizada com metadados verificáveis. Arquivo inacessível
permanece uma lacuna.

Alterações funcionais no inventário, como arquivo novo, removido ou com conteúdo
alterado, atualizam os critérios afetados. Reaproveitar o que continua vigente.
Quando houver achados graves, um verificador independente confere o código,
os testes, os contratos e as decisões aplicáveis. O verificador tem seus
próprios critérios e fornece evidência para confirmar, reclassificar ou
rejeitar cada achado grave.

### Correção, limites e retomada

- O gate de conclusão devolve os critérios abertos, a evidência ainda
  necessária e as próximas ações válidas. A correção deve responder a uma
  lacuna concreta. Um lembrete genérico ou uma nova versão do mesmo texto
  não constitui progresso.
- Preservar o trabalho aproveitável. Se uma atribuição retornar parcial ou
  inválida, o pai usa revisão e uma nova tentativa, transferência ou
  replanejamento conforme as regras vigentes. Tentativas arquivadas não
  aceitam decisão tardia. Aprovações e efeitos pendentes ou incertos mantêm
  suas regras de reconciliação.
- A raiz coordena o ciclo por critério. Distribui fatias independentes aos
  subagentes autorizados, acompanha resultados, verifica evidência e solicita
  correção específica para as lacunas. Uma nova tentativa recebe o trabalho
  restante e as evidências vigentes que pode consultar. O loop encerra com
  todos os critérios obrigatórios satisfeitos ou com resultado incompleto e
  retomável. Falta de progresso não autoriza reduzir o escopo.
- Reusar a supervisão durável para distinguir falta de progresso de espera
  legítima. Repetições equivalentes e orçamento esgotado levam a um estado
  incompleto e retomável com motivo específico. A retomada recupera critérios,
  inventário e evidências vigentes e continua pelas lacunas, sem repetir
  efeitos realizados.
- Observar tentativas de conclusão no gate e ciclos de ferramentas no ponto
  de observação de operações. O hook público de conclusão do Y roda após uma
  resposta sem chamadas de ferramenta. Uma sequência de chamadas repetidas
  pode continuar sem alcançá-lo. Avanço observável em evidência, revisão ou
  resolução de bloqueio deve reiniciar a contagem pertinente.
- Expor por inspeção e pela resposta final o que foi verificado, o que ficou
  aberto, por quê e como continuar. O estado do run e o estado da entrega
  permanecem distintos.

### Sequência de implementação

1. Registrar e projetar o contrato de conclusão no módulo `execution`.
   Integrar o gate da raiz e as ferramentas de tasks usando os pontos seguros
   públicos de Y. Validar primeiro um trabalho local substancial.
2. Integrar critérios e evidências ao brief, ao contrato de entrega e à
   revisão de filho. Reusar tentativas, CAS, retomada e os limites de
   supervisão existentes. Preservar contratos e gerações já persistidos.
3. Integrar inventário da árvore de trabalho, partições e evidência de
   cobertura. Manter filesystem e Git nos adapters e autoridade no Guard.
4. Integrar verificação independente e síntese. Expor o estado durável na
   inspeção e nos fluxos normais de chat, run e worker. Modelos e thinking
   continuam sob configuração, fora desta spec.

## Testing Decisions

- Usar `Service.Execute` com provider roteirizado como ponto de entrada principal. A composição real deve exercitar o módulo de execução, as ferramentas de tasks e delegação, o gate, a avaliação da cobertura, o verificador e a persistência. Reusar a mesma entrada na retomada. Afirmar resultados, efeitos admitidos, evidências e lacunas por interfaces observáveis.
- Reusar os testes existentes de entrega estruturada, recusa de resultado parcial, supervisão sem progresso, retomada pelo ID e isolamento de evidência por tentativa. Para armazenamento e retomada, seguir o padrão dos cenários com SQLite e providers roteirizados. O objetivo é testar comportamento com fixtures, sem depender de serviços pagos, ordem de gravações, prompts exatos ou formato privado do banco.
- Cobrir chat, CLI e TUI nos contratos de encaminhamento, apresentação e inspeção que mudarem. Reusar o fluxo de execução como cobertura das regras de negócio, mantendo as verificações de apresentação nas respectivas fronteiras.

### Cenários de aceitação

- Um provider roteirizado apresenta uma conclusão plausível sem corrigir um
  defeito de fixture. A raiz continua ou retorna incompleta. Só encerra como
  verificada após realizar a mudança e produzir evidência do resultado.
- Uma correção que passa no teste isolado e falha na integração continua
  aberta. Um agente sem filhos está sujeito à mesma regra.
- Um filho retorna `ready_for_review` com evidência inexistente, obsoleta ou
  associada a outra tentativa. O aceite falha e o dependente não é admitido.
- Uma revisão de plano tenta omitir uma obrigação ou torná-la opcional para
  terminar. O runtime recusa. Uma revisão que decompõe a obrigação preserva
  sua rastreabilidade e mantém a conclusão bloqueada enquanto faltar qualquer
  parte obrigatória.
- Um check que exige execução nativa é substituído por compilação cruzada.
  O critério de comportamento permanece aberto. Uma verificação alternativa
  que demonstra a mesma propriedade pode satisfazer o critério.
- Uma mudança em persistência passa nos checks do autor, mas o verificador
  encontra uma lacuna na recuperação. A conclusão fica bloqueada até que o
  autor corrija o problema e a correção seja verificada em nova revisão.
- Concluir uma task filha e atualizar automaticamente sua ancestral não
  satisfaz os critérios próprios da ancestral. Normalizar a identidade da task
  antes de verificar vínculos e critérios.
- Uma auditoria roteirizada repete a sessão original. Quatro entregas
  amostrais não fecham o inventário. Leitura truncada, falha ou simples
  listagem não conta. Uma mudança em um arquivo reabre somente a lacuna dele.
- O verificador recebe um achado grave que descreve um comportamento já
  aceito por ADR e registra a classificação correta com evidência.
- Com orçamento esgotado, o resultado é incompleto e indica o trabalho
  restante. Retomar da mesma sessão preserva verificações válidas. Testar
  também compaction, cancelamento, aprovação e checkpoint legado.
- Uma sequência de conclusões equivalentes e um ciclo de ferramentas sem
  avanço tornam a lacuna acionável. Uma espera por aprovação, um filho ativo
  ou uma sequência de leituras que amplia cobertura não dispara o mesmo
  diagnóstico.
- Um pedido curto continua apto a terminar sem inventário ou verificação
  independente. Rodar a matriz de cenários com providers roteirizados e medir
  falsos aceites, falsos bloqueios, retrabalho e custo. Comparar qualidade de
  conclusão por cenário, sem usar a quantidade de atividade como proxy.

## Out of Scope

- Escolha de modelos e níveis de thinking por papel. Essas decisões pertencem à configuração dos agentes.
- Treinamento de modelos ou mudanças no loop do SDK Y. O Opera aplica critérios e supervisão pelos pontos públicos do runtime.

## Further Notes

As decisões específicas de auditoria constam do [ADR 017](../../docs/adr/017-audit-coverage.md). As regras existentes de supervisão, aprovações e identidade de tentativa seguem o [ADR 016](../../docs/adr/016-delegation.md). O [glossário](../../GLOSSARY.md) define o vocabulário usado aqui.

O hook de conclusão atual atende raiz e filhos, verifica planos persistidos e aceita listas vazias. O gerenciador de tasks aceita um ID e pode concluir ancestrais automaticamente. O aceite de filhos já distingue estado de execução e estado da entrega e bloqueia entregas parciais obrigatórias em planos novos. A mudança estende essas fronteiras para vincular a conclusão a critérios e evidências verificáveis.

Na sessão que motivou esta spec, quatro revisões amostrais foram aceitas em um pedido de auditoria ampla. O cenário de regressão deve reproduzir esse descompasso sem depender de tempo de parede, quantidade de chamadas ou das respostas exatas daquela sessão.

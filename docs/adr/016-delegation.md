# ADR 016 — Delegação local e supervisão por padrão

Status: aceita.
Data: 2026-12-19.

## Contexto

Y continua executando cada run pelo runner público. O módulo `execution` do Opera
é dono do plano durável, admissão, tentativas, revisão e recuperação dos filhos.
Os filhos são locais ao processo e compartilham o workspace da raiz. O Opera não cria daemon, worktree, worker remoto nem um segundo loop de agente.

A disponibilidade de ferramentas deve respeitar as permissões da execução e
preservar a identidade das aprovações em checkpoints antigos.

## Decisão

O pacote de trabalho registra planejamento, revisão e mensagens em toda
composição que o inclui. Não há opção de ativação. O modo de execução, o perfil
e a profundidade limitam as operações disponíveis. Filhos no limite de
profundidade podem colaborar pelo quadro sem criar novos descendentes.

O modelo do pai calibra a profundidade de cada pedido com o contexto da conversa
na inferência normal, antes de montar tarefas ou propor atribuições. Buscas
pontuais param na primeira resposta confirmada que satisfaça o pedido. Trabalho
profundo pode ser decomposto em entregas verificáveis. A decisão orienta o uso
das ferramentas existentes e está sujeita aos contratos de trabalho e às
permissões vigentes.

O pai pode trabalhar localmente ou propor um grafo de atribuições. O Opera valida IDs, dependências,
ciclos, escopos e referências a tasks antes de gravar a revisão por CAS. Só nós
prontos e sem conflito de escopo entram na fila. Resultado de filho não libera
dependentes: o pai inspeciona evidência e aceita ou rejeita cada tentativa com
`subagent_review`. A omissão de `attempt` equivale à tentativa 1; depois de uma
retomada ou retry, a revisão precisa informar o número vigente. Uma rejeição não
autoriza replay de efeitos. Para continuar uma atribuição bloqueada ou rejeitada
como pai, `subagent_takeover` valida o dono do plano, a revisão esperada, a
tentativa vigente e o estado final do filho, e faz uma transição por CAS. A
identidade lógica e o ID da atribuição permanecem; o número de tentativa avança,
a referência ao run anterior sai da tentativa vigente e seu ID, proprietário,
estado e evidência ficam no histórico da atribuição. O run anterior não é
retomado. A transição é idempotente para a mesma revisão e tentativa e não
altera dependências. Só o aceite explícito da tentativa do pai libera trabalho
dependente. Aprovações pendentes e efeitos `pending`/`in_doubt` bloqueiam a
transferência até reconciliação explícita. O histórico guarda a revisão de
origem do pedido. Com `takeover_revision` maior que zero, a repetição só é
aceita com essa revisão exata; qualquer outra é rejeitada, inclusive depois que
o pai aceita a tentativa. Registros legados sem o campo (`takeover_revision`
zero) não preservam a chave original. Enquanto o nó está `running`, só a
revisão `plan.Revision-1` pode repetir a transferência. Depois do aceite, a
compatibilidade permite `plan.Revision-1` ou `plan.Revision-2`. `ReviewDelegationNode`
não incrementa `plan.Revision`: no aceite normal, a revisão continua em 5 e os
candidatos são 4 e 3. Se o plano avançar para 6 depois do aceite, os candidatos
são 5 e 4. Não é possível distinguir esses candidatos nos dados antigos. Esse
é um compromisso explícito para repetição idempotente somente de leitura, sem
mutação; revisões fora da janela são rejeitadas. Quando o pai precisa alterar
escopo ou reestruturar o plano, pode revisá-lo com um novo ID por entrega
rejeitada, preservando a task e os demais nós comprometidos. Nesse caso, o
plano arquiva a atribuição anterior em `RejectedHistory`, reserva o ID antigo
e exclui a entrega rejeitada da síntese final.

Para corrigir uma entrega rejeitada sem alterar a atribuição, `subagent_retry`
exige o ID estável, a revisão do plano, a tentativa vigente e um contexto de
correção de até 4096 bytes. Uma transição por CAS arquiva o run rejeitado,
mantém escopo e dependências, avança a tentativa e limpa a referência de run
vigente. A admissão usa uma chave própria por tentativa, então cada nova
execução recebe um ID de run distinto. Repetir a mesma revisão, tentativa e
correção retorna o plano vigente sem admitir outro filho. Resultado atrasado
permanece no histórico, e uma revisão da tentativa anterior aponta para a
tentativa vigente. Aprovações pendentes e efeitos `pending`/`in_doubt` bloqueiam
o retry até reconciliação explícita. Retomar um checkpoint existente segue o Y
e continua no mesmo run; não cria uma tentativa de correção. Depois de duas
entregas inválidas para a mesma atribuição, a orientação e a projeção preferem
`subagent_takeover` somente quando a atribuição é do filho, está bloqueada ou
rejeitada, o run registrado existe e terminou, e não há efeito `pending`/`in_doubt`;
um novo retry deve mudar a estratégia. Uma rejeição de atribuição do pai exige
replanejamento com um novo ID, pois o takeover aceita apenas atribuições do
filho. A orientação de conclusão aplica as mesmas verificações de proprietário,
estado final e efeitos antes de recomendar takeover. Um filho ainda ativo mantém
a ação de monitoramento ou espera; a ausência do registro mantém revisão ou
replanejamento, e efeitos pendentes preservam a reconciliação obrigatória. A
supervisão persiste diagnósticos sanitizados de falta de progresso por run. Dois
erros equivalentes consecutivos apresentam inspeção do estado atual e mudança de
estratégia como recuperação. Três replanejamentos
ou revisões idempotentes equivalentes sem avanço apresentam a mesma recuperação.
A assinatura de plano usa escopos normalizados pelo planejador, e a identidade do
nó integra a assinatura de erro de revisão obsoleta. Replays de rejeições
arquivadas contam como revisão idempotente da tentativa correspondente. A
assinatura e a marca de progresso persistidas são hashes; não contêm texto de
erro, evidência ou contexto. Ferramentas de inspeção somente leitura, incluindo
`subagent_list`, não avançam a marca. Somente operações concluídas do pai e
mudanças observáveis em atribuições ou checkpoints reiniciam a sequência de
planos equivalentes; operações falhas não alteram a marca. A projeção somente
leitura suprime um diagnóstico assim que a marca
persistida difere do progresso atual; JSON inválido do diagnóstico é ignorado sem
bloquear a inspeção de atribuições ou resultados já concluídos. Replanejamentos
repetidos enquanto um filho está enfileirado, executando ou aguardando aprovação
não contam como falta de progresso. A espera por filho continua orientada por
conclusão ou cancelamento de evento e libera a capacidade ocupada pelo pai
enquanto aguarda.

Repetir a mesma decisão para a mesma tentativa e evidência retorna o plano atual
sem gravar uma nova decisão. Uma referência arquivada permanece consultável e,
quando substituída, aponta para o nó vigente e sua tentativa; uma decisão nova
contra essa referência informa o histórico e a ação de revisão vigente. A
projeção de supervisão mantém o estado do run separado do estado da entrega:
um run concluído pode aguardar revisão, ser aceito ou permanecer como entrega
rejeitada arquivada.

O pai pode encerrar uma atribuição ainda não aceita apenas quando o nó foi
declarado com `optional: true`; o valor ausente é `false`, inclusive em planos
persistidos antes desse campo. `subagent_close` registra o ID do pai como autor,
motivo obrigatório e revisão de origem. A mesma
revisão, tentativa e motivo repetem a decisão sem mutação; outro pedido contra a
atribuição encerrada é rejeitado. O estado `abandoned` não é aceite e não cancela
o run filho. Atribuições dependentes continuam bloqueadas até uma revisão do
plano ou seu próprio encerramento. Um filho ativo precisa terminar antes do
encerramento, e aprovação pendente ou efeito `pending`/`in_doubt` exige resolução
ou reconciliação explícita.

Buscas alternativas são opt-in por `alternative_group` em nós de filho somente
leitura, com `read_scope` explícito e sem `write_scope`. O Guard aplica uma lista
de ferramentas de leitura tanto na composição quanto na chamada; ferramentas de
mutação do workspace, do estado de trabalho ou externas são bloqueadas mesmo
quando declaradas em um brief. Escopo de leitura vazio em registros malformados
falha fechado. Cada grupo tem ao menos duas atribuições com o mesmo `task_id`,
estado optional e pré-requisitos. A primeira entrega que o pai verificar e
aceitar com `subagent_review` satisfaz o grupo; um resultado em revisão apenas encerra a
espera desse grupo para o pai inspecioná-lo e ainda não libera dependentes. Uma
dependência que referencia um membro do grupo é liberada quando qualquer membro
é aceito. A aceitação é única por grupo. O Opera cancela e drena os demais
filhos, verifica operações duráveis e só então persiste os nós como
`superseded`, ligados ao vencedor. Um lock indisponível ou efeito `pending` /
`in_doubt` mantém a reconciliação bloqueada; retomar a árvore tenta reconciliar
novamente. Checkpoints e planos sem `alternative_group` mantêm a semântica
all-required. A ferramenta atual expõe o novo campo, enquanto seu schema
histórico continua disponível para checkpoints anteriores.

### Limites e autorização

- Até 32 nós por plano e 64 filhos por pai; `agents.max_concurrent` começa em 4
  e aceita 1–32, e `agents.max_depth` começa em 1 e aceita 0–8.
- `limits.worker_tokens=0` não configura teto explícito de tokens da árvore.
  Orçamentos de contexto, saída, chamadas e capacidade continuam aplicáveis.
- No quadro de colaboração: 4 KiB por mensagem, 32 mensagens por página,
  16 KiB de atualização incorporada por ponto seguro e 1 MiB por árvore. O
  quadro não tem TTL; ao atingir o limite, recusa novas mensagens até remoção
  explícita dos dados da sessão.
- Plano, revisão e quadro são coordenação, não grants de efeito. O Guard aplica
  os limites de runtime mode, perfil e política no anúncio e na chamada. O filho
  usa o mesmo caminho durável de execução e a mesma fila de workspace; operações
  externas ainda passam por autorização/aprovação própria. Nenhuma aprovação
  pertence a outro run. Escopos declarados restringem o trabalho, mas não são
  sandbox de sistema operacional. Texto do quadro não altera ACLs nem aprova
  efeitos.

### Recuperação

`resume`/`retry` explícito da raiz aciona a reconciliação da árvore; não há
supervisor residente depois que o processo termina. Durante uma execução
autorizada, uma falha transitória marcada recuperável pelo Y e confirmada por
checkpoint pode ter até duas retomadas automáticas, com atrasos de 1 s e 4 s e
jitter determinístico limitado a 20%. Um checkpoint concluído recompõe o
resultado sem nova inferência. Cancelamento explícito, falha determinística e
tentativas esgotadas não recebem retry automático. Aprovação pendente continua
no run alvo (código 3); operação `pending`/`in_doubt` bloqueia a retomada e exige
reconciliação explícita (código 4). Cancelar ou fechar o processo não desfaz
efeitos já enviados.

A recuperação deriva as tentativas ativas dos nós vigentes do plano. IDs de runs
arquivados em `history` ou `rejected_history` permanecem disponíveis para
inspeção, mas não são redistribuídos. O contador de posse do run filho continua
independente do número da tentativa lógica da atribuição. Antes de ignorar um
run arquivado, a recuperação ainda verifica operações incertas e bloqueia a
árvore quando encontra um efeito pendente. Uma falha de leitura ou gravação da
persistência interrompe a recuperação com erro visível e orienta a resolver o
problema de armazenamento antes de repetir a retomada; ela não infere sucesso
nem suprime o erro.

Ao retomar uma aprovação da árvore, o ID informado seleciona o run filho que a
solicitou, mesmo que outros filhos tenham aprovações pendentes. O executor recebe
o ID desse filho e a decisão original; depois, as demais aprovações continuam
pendentes nos respectivos runs. Uma aprovação de filho nunca é encaminhada como
autorização da raiz.

Inspeção, export e projeções de supervisão são somente leitura e não iniciam
providers ou filhos. A projeção exibe estado, tentativa, classe de evidência,
checkpoint e próxima ação; não expõe prompts, mensagens, texto de revisão ou
posse de processo. `subagent_list`, `sessions supervision` e `/agents` apresentam
o diagnóstico de falta de progresso com a mesma contagem, limiar e ação
preferencial; quando ativo, os detalhes estruturados de `subagent_list` incluem
`children` e `no_progress`.

Cada plano tem uma trilha local independente de eventos, armazenada por run pai
com CAS, sequência durável e retenção limitada. O plano guarda sua revisão, e a
trilha guarda o ID do nó, tentativa lógica, run relacionado, tipo e código
sanitizado. Ela registra decisão, admissão, mudanças de estado, entrega, aceite ou
rejeição, espera, bloqueio, transferência, nova tentativa, fechamento, recuperação
e falta de progresso. Uma linha malformada é ignorada e produz somente um
diagnóstico estrutural sanitizado; ela não impede ler o plano ou outras sessões.
`sessions delegation-events <run-id>` e `sessions export` projetam somente esses
campos permitidos; argumentos, brief, evidência textual, mensagens, credenciais e
detalhes de posse nunca entram no evento. Planos históricos sem trilha persistida
derivam a visão a partir das tentativas e decisões que já foram armazenadas.
Inspeção e export abrem bancos existentes em modo somente leitura, não migram nem
criam bancos e não preenchem o índice de sessões. A comparação offline
local/delegada usa observações do runtime e intervalos controlados para duração,
espera, sobreposição, tokens, aceite e retrabalho; não usa thresholds de tempo de
parede.

### Compatibilidade

Execuções novas usam o planejador por padrão. `subagent_takeover` e
`subagent_close` alteram o conjunto de descritores e, portanto, a geração de
ferramentas das novas composições. Checkpoints planejados anteriores continuam
retomáveis com sua geração original: a composição reconhece a geração sem essas
ferramentas, e filtros e identidade da runtime view as omitem. Checkpoints
anteriores a `session_context_read` reconhecem a composição sem essa ferramenta
e sem `subagent_takeover` ou `subagent_close`. Os IDs e dados históricos não são
reescritos; outros digests incompatíveis continuam bloqueando a retomada.

Alterar as referências embutidas da skill `opera` mudaria seu digest fixado.
Conforme ADR 012, checkpoints que dependem do conteúdo anterior podem precisar do
build original para retomar. Esta etapa atualiza a documentação externa e deixa
inalterado o bundle builtin.

## Evidência e limites da decisão

Os relatórios 01–07 registram testes dirigidos offline para preservação do
registro legado, idempotência/CAS, planos inválidos sem admissão parcial,
aceitação antes de dependências, scopes, ACL/deduplicação do quadro, locks de
processo, recuperação de checkpoint/operação incerta e projeções redigidas. O
takeover cobre CAS concorrente, repetição idempotente, tentativa obsoleta,
conclusão atrasada, bloqueio por efeito pendente/incerto, a ferramenta registrada
e as projeções de CLI e TUI. Há
barreiras determinísticas para sobreposição de filhos e teste de recuperação
após morte de subprocesso. Os resultados detalhados e falhas conhecidas estão em
[F3 validation](../f3-validation.md).

O ensaio sintético mostrou sobreposição dos filhos e aumento do custo total
para tarefas curtas. Priorizar execução local nesses casos. O ensaio não mede uso faturado
nem reproduz a queda durante cada efeito externo. A posse depende do lock do SO
e do CAS. Um executor ainda vivo que ignora cancelamento não pode ser substituído
com segurança apenas pelo tempo decorrido.

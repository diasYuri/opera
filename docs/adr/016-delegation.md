# ADR 016 — Delegação local e supervisão por padrão

Status: aceita.
Data: 2026-12-16.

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

O pai pode trabalhar localmente ou propor um grafo de atribuições. O Opera valida IDs, dependências,
ciclos, escopos e referências a tasks antes de gravar a revisão por CAS. Só nós
prontos e sem conflito de escopo entram na fila. Resultado de filho não libera
dependentes: o pai inspeciona evidência e aceita ou rejeita cada tentativa com
`subagent_review`. A omissão de `attempt` equivale à tentativa 1; depois de uma
retomada ou retry, a revisão precisa informar o número vigente. Uma rejeição não
autoriza replay de efeitos. O pai revisa o plano com um novo ID por entrega
rejeitada, preservando a task e os demais nós comprometidos. Pode assumir a
correção ou delegá-la. O plano arquiva a tentativa e o motivo da rejeição,
reserva o ID antigo e exclui a entrega rejeitada da síntese final.

Repetir a mesma decisão para a mesma tentativa e evidência retorna o plano atual
sem gravar uma nova decisão. Uma referência arquivada permanece consultável e,
quando substituída, aponta para o nó vigente e sua tentativa; uma decisão nova
contra essa referência informa o histórico e a ação de revisão vigente. A
projeção de supervisão mantém o estado do run separado do estado da entrega:
um run concluído pode aguardar revisão, ser aceito ou permanecer como entrega
rejeitada arquivada.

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

Inspeção, export e projeções de supervisão são somente leitura e não iniciam
providers ou filhos. A projeção exibe estado, tentativa, classe de evidência,
checkpoint e próxima ação; não expõe prompts, mensagens, texto de revisão ou
posse de processo.

### Compatibilidade

Execuções novas usam o planejador por padrão. Na retomada, o host compara a
geração persistida com os descritores atuais e as combinações históricas sem
o pacote de contexto ou sem as quatro novas ferramentas. O filtro de ferramentas
e a identidade da runtime view respeitam a geração original. Outros digests
incompatíveis continuam bloqueando a retomada. Preservar os dados da árvore
e restaurar uma composição compatível nesse caso.

Alterar as referências embutidas da skill `opera` mudaria seu digest fixado.
Conforme ADR 012, checkpoints que dependem do conteúdo anterior podem precisar do
build original para retomar. Esta etapa atualiza a documentação externa e deixa
inalterado o bundle builtin.

## Evidência e limites da decisão

Os relatórios 01–07 registram testes dirigidos offline para preservação do
registro legado, idempotência/CAS, planos inválidos sem admissão parcial,
aceitação antes de dependências, scopes, ACL/deduplicação do quadro, locks de
processo, recuperação de checkpoint/operação incerta e projeções redigidas. Há
barreiras determinísticas para sobreposição de filhos e teste de recuperação
após morte de subprocesso. Os resultados detalhados e falhas conhecidas estão em
[F3 validation](../f3-validation.md).

O ensaio sintético mostrou sobreposição dos filhos e aumento do custo total
para tarefas curtas. Priorizar execução local nesses casos. O ensaio não mede uso faturado
nem reproduz a queda durante cada efeito externo. A posse depende do lock do SO
e do CAS. Um executor ainda vivo que ignora cancelamento não pode ser substituído
com segurança apenas pelo tempo decorrido.

# ADR 013 — Backstage da sessão, Context Mode e compactação por camadas

Status aprovado e implementado (revisão Context Mode sobre Y v1.4.0).

**Backstage** é o gerenciador de trabalho em segundo plano do Opera e dono da
organização, indexação, compactação, reconstrução e publicação de **Context
Mode**. O Y continua responsável pela execução do agente, pelo transcript, pelos
checkpoints e pelas operações.

## Três representações

O estado da conversa separa três papéis explícitos:

1. **Histórico durável do Y** — fonte de verdade de mensagens, chamadas de
   ferramenta, resultados e checkpoints. A compactação automática nunca
   reescreve esse transcript.
2. **Estado derivado e arquivo do Context Mode** — manifesto versionado por CAS,
   segmentos imutáveis com `SourceRef` durável (`opera_boundary`,
   `compaction_archive`, `opera_segment_store` ou `tool_output_archive` sob
   política explícita), páginas de índice incrementais e cache descartável sob
   `$OPERA_DATA_DIR/cache/context-segments` (`0700`/`0600`, reconstruível sem
   inferência). `$OPERA_DATA_DIR/sessions/<hash>/context.md` permanece um
   espelho humano reparável derivado da revisão publicada.
3. **Projeção ativa da requisição** — visão montada por `PrepareContext` a
   partir da revisão publicada mais mensagens novas, hidratada e medida antes do
   envio ao provider.

## Camadas lógicas

| Ordem | Camada | Papel e garantia |
| --- | --- | --- |
| 1 | System Prompts intactos | Instruções montadas por `BuildPrompt`, Y e hooks autorizados. Nunca resumidas nem arquivadas. |
| 2 | Memory Context | Recall opcional do workspace já resolvido pelo Y (consentimento e teto preservados; nunca contado duas vezes). |
| 3a | Context Mode · Regras | Instruções explícitas do usuário com origem humana verificável (`OriginHumanPrompt`/`OriginHumanControl`), escopo, vigência e substituições/revogações. Nunca altera política, permissão ou aprovação. |
| 3b | Context Mode · Tarefa | Estado derivado de `Work.Tasks` e supervisão (IDs, tentativa real sem retries de transporte, falhas e resultados aceitos separados de rejeitados). |
| 3c | Context Mode · Índice | Entradas curtas de segmentos arquivados relevantes e recentes, com total omitido e instrução de busca quando `session_context_read` está autorizada. |
| 4 | Context Summarized | Síntese incremental apenas do delta do prefixo excluído da cauda (evolução de L1/L2/L3 com referências a `seg_...`, teto local de stream e suporte a Unicode acima de 5.000 bytes). |
| 5 | Cauda original | Mensagens consecutivas até o presente, íntegras, em ordem e sem duplicação. |

As camadas 3 e 4 são projetadas como dados históricos delimitados com `Details`
interno (`opera_origin: "context_mode"`), invisível no wire e jamais tratado
como fala humana ou prova de consentimento de memória. Recursos transitórios de
hooks (separados via `a.Snapshot()`) e avisos do quadro (`board_notice`)
conservam a posição do protocolo, entram na medição e ficam fora da cauda e do
arquivo.

## Corte, cauda protegida e medição

- A política padrão preserva pelo menos **10% da janela operacional de contexto,
  com mínimo de 20.000 tokens estimados de conversa** (`max(20.000, 10% da
  janela operacional)` — ex.: 20.000 em janelas de 64k–200k; 40.000 em 400k;
  100.000 em 1M) em mensagens originais intactas, em grupos atômicos indivisíveis
  (chamada do assistente + todos os resultados correlatos; nunca corta chamadas
  pendentes). Conversas menores preservam tudo.
- A medição padrão usa o contador heurístico local versionado
  `opera_local_heuristic/v1` (`Exact: false`, margem conservadora de 15% e
  custo de 1.024 tokens por imagem inclusive antes da hidratação). Sem tokenizador
  exato confiável no SDK, a interface declara contagem estimada (`~`/`est.`).
  Mudanças de modelo ou versão invalidam medições em cache.
- O gatilho preventivo de **60%** da menor janela configurada/conhecida (38.400
  na janela padrão de 64.000) é distinto do teto de entrada (janela menos saída
  reservada) e da meta dinâmica de retenção `max(20.000, 10% da janela
  operacional)`.
- Sob pressão, o renderizador reduz primeiro as camadas derivadas
  (`ModeFull -> ModeCompact -> ModeMinimal`). Somente quando a parte obrigatória
  com a cauda inteira excede o teto a cauda é reduzida (ou uma troca enorme já
  concluída é movida em emergência), emitindo aviso estruturado
  (`tail_reduced`, `emergency_archive` ou `window_blocked`) **antes** do envio.
  Ao voltar a uma janela maior, a cauda ampla é reconstruída da fonte durável.
- Falhas/timeouts do sumarizador ou streams truncados (sem `StopEvent`) nunca
  publicam revisão parcial, não entram em loop de retry e contabilizam cada
  tentativa (inclusive retries).

## Pipeline do Backstage e isolamento

O Backstage pertence ao serviço de execução, usa até dois workers por
composição com serialização por sessão ou run privado, coalescência de
observações substituíveis, filas limitadas justas para comandos/leituras e
drenagem antes de providers e stores. Regras e tarefa são atualizadas abaixo de
60% sem inferência; consolidação onerosa ocorre apenas com pressão, pedido
manual ou ganho líquido (`HasNetGain`).

Cada subagente mantém projeção e índice privativos; não acessa segmentos de
irmãos nem promove material à raiz. Acesso a prefixo delimitado da raiz exige
`ContextReadRootGrant` explícito no runtime.

## Recuperação progressiva (`session_context_read`)

O pack `session-context` registra `session_context_note` (fatos atribuídos sem
autoridade de regra, consolidados por revisão) e `session_context_read` (busca
textual paginada e leitura por ID de segmento com cursor opaco vinculado a
escopo, consulta e revisão). O handler verifica perfil, política, geração e
escopo no runtime; nunca aceita caminhos, SQL ou sessão escolhida pelo modelo.
Em cache ausente ou corrompido, reconstrói o segmento a partir do `SourceRef`
durável validando SHA-256 sem inferência.

Checkpoints de gerações legadas (pré-`session_context_note` ou
pré-`session_context_read`) preservam sua geração e aprovações pendentes. Sem
autorização de leitura, a ferramenta e IDs `seg_...` inacessíveis não são
anunciados e a projeção não omite prefixo recuperável.

## Compactação manual, branches e migração

- `/compact` e `opera compact <run-id>` executam via job explícito do Backstage
  com cauda protegida de `max(20.000, 10% da janela operacional)` tokens
  estimados, jornal versionado (`format v2`) no fluxo
  `prepared -> published -> committed`, reescrita para `[marcador] + cauda`,
  replay preservado e reaproveitamento de síntese automática válida. Sem prefixo
  elegível, retornam aviso informativo sem inferência nem reescrita. Propostas
  sem ganho líquido (`ErrSummaryNoNetGain`) são recusadas.
- `ForkSummary` usa composição de execução com Backstage e isola o arquivo na
  fronteira do branch (sem acesso a mensagens futuras da origem). Sem prefixo
  elegível, copia o histórico íntegro com aviso de que não houve redução.
- Leitura dupla preserva registros antigos sem alteração destrutiva:
  compactações automáticas legadas que cobriram 100% reconstroem a cauda do
  original durável; compactações manuais legadas percorrem a cadeia de arquivos
  em `compactions`; marcadores órfãos sem arquivo registram `LegacyGap: true`
  explicitamente sem fabricar fatos. Journals pendentes são recuperados por
  sessão sem misturar linhagens.

## Ativação, reversão e fronteiras do SDK Y v1.4.0

- **Ativação:** após validação offline da matriz de avaliação, o caminho padrão
  opera com leitura dupla e publicação via `ContextArchive` + manifesto CAS.
- **Compatibilidade e reversão:** checkpoints criados com um digest anterior
  da skill embarcada `opera`, assim como checkpoints pré-builtin, mantêm
  retomada direta (forward resume) sem bloqueio. Manter sempre os arquivos
  duráveis do Y e de `context-segments` e um leitor compatível com os dois
  formatos. **Nunca** fazer downgrade para um binário incapaz de ler
  checkpoints/manifests novos.
- **Fronteiras do SDK Y v1.4.0:**
  - `CountTokens` não declara se o valor é exato ou fallback heurístico; por
    isso o Opera usa `opera_local_heuristic/v1` declarado como estimado.
  - Recuperação automática pós-rejeição de overflow do provider (1 retry seguro)
    permanece condicionada à futura API pública no Y que classifique HTTP 400
    de overflow e exponha sinal antes de qualquer saída parcial, independente
    de `WithMaxRetries(0)`. Hoje o Opera reporta erro acionável e preserva o
    checkpoint intacto.

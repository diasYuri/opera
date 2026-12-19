# Context Mode e histórico de sessão do Opera

Plano de implementação • 17 de dezembro de 2026 • Base local 7e3f983 com mudanças pendentes no sumarizador • Y v1.4.0

## Decisões de produto

- Preservar os últimos **20.000 tokens de conversa** em mensagens originais, inclusive em compactação manual e criação de sessão resumida. Se houver menos, preservar tudo. Reduzir somente por incompatibilidade com a janela efetiva, com aviso explícito.
- Executar organização, indexação, compactação, reconstrução e publicação no Backstage. O caminho de inferência usa uma visão pronta. Pode aguardar o worker quando a requisição não cabe.
- Arquivar o prefixo fora da visão ativa, com índice durável por sessão, arquivo temporário privado e reconstrução sob demanda após reinício.
- Registrar como regras somente instruções explícitas do usuário com origem e escopo. Oferecer uma ferramenta com busca textual e leitura paginada por ID a partir de um índice curto.
- Aplicar a mesma política ao chat, modo acessível, headless, filhos, continuação, retomada, `/compact`, `opera compact` e `ForkSummary`. Quando não há prefixo elegível, compactar informa isso sem inferência ou reescrita.

Os nomes de registros e ferramenta, os limites auxiliares e o desenho de migração abaixo são propostas técnicas. O plano não altera contratos em vigor até a implementação.

## O que o modelo recebe

| Ordem | Camada | Fonte, atualização e limite |
|---|---|---|
| 1 | System Prompts intactos | Preservar as instruções montadas por [BuildPrompt](../../internal/modules/execution/prompt_builder.go), pelo Y e pelos hooks autorizados. Nunca resumir, arquivar ou remontar por parsing. |
| 2 | Memory Context | Recall opcional do workspace já resolvido pelo Y. Preservar consentimento, limites e desligamento. A sessão não salva fatos automaticamente nessa memória. |
| 3a | Context Mode • regras | Instruções vigentes com citação curta, referência à mensagem, escopo e eventual substituição. |
| 3b | Context Mode • tarefa | Objetivo, critério de aceite, estado, tentativa atual, últimas ações relevantes, falha ou incerteza, próximo passo e referências a evidências. |
| 3c | Context Mode • índice | Tópicos e trechos úteis para a tarefa, recência, intervalo, ID, indicação de conteúdo adicional e forma de busca. |
| 4 | Context Summarized | Síntese incremental do prefixo excluído da cauda. Decisões, evidências, resultados, alternativas descartadas e questões abertas com referências. |
| 5 | Cauda original | Mensagens consecutivas até o presente, inclusive o pedido novo, sem paráfrase, corte interno, reordenação ou duplicação. |

A ordem é lógica. O Y resolve fontes no SystemPrompt antes de `WithBeforeRequest` (Y v1.4.0, `pkg/agent/request.go`). Preservar esse bloco e contar memória uma vez. Projetar 3 e 4 como dados históricos delimitados fora das instruções privilegiadas, com marca interna distinta de mensagens humanas. Nunca gravar blocos sintéticos como fala do usuário ou usá-los para provar consentimento. Recursos transitórios de hooks e avisos do quadro conservam a posição exigida pelo protocolo e entram na medição, fora da contagem da cauda e do arquivo. Confirmar a separação por origem em cada integração. Se o SDK não expuser identidade suficiente, exigir contrato público no Y antes de arquivar material ambíguo.

**Exemplo.** Após investigar três falhas, o usuário pede para retomar a segunda. A camada 3 mostra a tentativa atual e uma entrada curta como `seg_82 · migração SQLite · segunda tentativa · falha de lock`. A camada 4 preserva a decisão tomada. A ferramenta pode devolver o trecho exato do erro de lock. A conversa recente segue íntegra. Sem prefixo arquivado, omitir o índice e a síntese. A conversa pode ter tarefa e regras mesmo antes da primeira compactação.

## Corte e orçamento

1. Usar o histórico original elegível do run, com identidade estável por posição e digest quando não houver ID. Excluir resumos legados sintéticos da contagem de conversa. A unidade mínima é uma mensagem completa ou o conjunto da chamada do assistente com todos os resultados correlatos, inclusive paralelos. Não cruzar chamadas pendentes. Manter o pedido ativo acessível integralmente. Se ficar antes da cauda em turno longo, fixá-lo uma vez fora dela e contabilizá-lo à parte.
2. Percorrer grupos do fim para o início até atingir **pelo menos 20.000** ou esgotar o histórico. Incluir inteiro o grupo que cruza a fronteira. A cauda pode ter mais de 20.000. Com 18.500 recentes e uma troca anterior de 3.200, ficam 21.700 quando couberem. Com 12.000 no total ficam os 12.000. Intacta significa o que entrou no transcript após os limites originais de ferramenta e mídia. Não recuperar bytes ausentes por suposição.
3. Medir cumulativamente com o contador do modelo quando confiável e disponível. O [medidor atual](../../internal/modules/summarizer/window.go) usa estimativa local do Y. `CountTokens` também pode ser heurístico. Registrar método, modelo e versão. Sem tokenizador exato, declarar 20 mil **estimados**, usar margem conservadora calibrada por idioma, código e mídia e medir desvio contra uso observado. Não afirmar precisão exata sem evidência. Invalidar cálculos na troca de modelo.
4. Reservar saída conforme o modelo. Com janela conhecida, teto de entrada = mínimo entre `limits.context_tokens` e janela menos saída reservada. Sem metadados, seguir o fallback documentado e sinalizar estimativa. Descontar sistema já resolvido, schemas, avisos, pedido fixado e mídia uma única vez. Medir de novo a requisição final hidratada. O gatilho de 60% da menor janela configurada/conhecida continua preventivo. Nunca usar 60% como teto de retenção. Na configuração padrão de 64.000 com modelo compatível, o gatilho é 38.400.
5. Quando faltar espaço, primeiro retirar duplicações e reduzir índice, histórico rápido, síntese e demais dados opcionais até a representação mínima para recuperar o arquivo. Manter restrições ativas, estado incerto e pedido atual. Só se a parte obrigatória com a cauda inteira exceder o teto, selecionar o maior sufixo íntegro viável e avisar antes do envio. Informar alvo, retido, limite, motivo e ação possível em chat, acessível e headless. Registrar o motivo mesmo se o canal de avisos opcionais estiver cheio. Ao voltar a uma janela maior, reconstruir a cauda pela fonte durável.
6. Se nem o pedido e o mínimo obrigatório couberem, bloquear com diagnóstico sem truncar o pedido nem repetir ferramentas. Uma troca recente enorme já concluída pode migrar inteira ao arquivo nessa exceção, com referência explícita e aviso. Não deslocar uma operação pendente. Não degradar por indisponibilidade, timeout ou erro do sumarizador.

A prevenção requer prefixo novo e ganho líquido após incluir todos os blocos. Se o custo for dominado por sistema, ferramentas ou cauda protegida, não reagendar a mesma entrada a cada chamada. Reavaliar ao mudar cobertura, estado, modelo ou pressão. Uma rejeição real do provider exige distinguir overflow confirmado de falha transitória. Permitir no máximo uma recuperação pela API pública do Y quando a rejeição for anterior a qualquer efeito ou resposta parcial e houver redução segura. Sem esse contrato, reportar erro e preservar o checkpoint.

## Context Mode como estado derivado

- **Regras.** Guardar trecho literal sanitizado, fonte humana verificável, posição, escopo (tarefa, sessão ou trecho do trabalho), vigência e referência à correção que a substituiu. Role user sozinho é insuficiente. Excluir citações, conteúdo de arquivos, coleções de exemplos, ferramentas, agentes, resumos e mensagens de controle. Se a intenção ou origem for ambígua, deixar como evidência. Nova orientação explícita prevalece no escopo aplicável. Revogação retira a regra ativa e preserva sua história. Nenhuma regra altera política, aprovação ou permissão.
- **Tarefa.** Ler [Work.Tasks](../../internal/modules/execution/work.go) e [supervisão](../../internal/modules/execution/supervision_projection.go) para IDs, tentativas e resultados aceitos. Distinguir execução, revisão e aceite. Sem plano formal, usar objetivo observável e omitir tentativa desconhecida. Não converter retry de transporte em tentativa da tarefa. Apontar para registros operacionais em caso de dúvida. Uma troca de objetivo encerra o anterior no histórico. Enquanto o Backstage atualiza, omitir dados obsoletos e preservar a orientação nova na cauda.
- **Notas.** Manter `session_context_note` como fato atribuído e limitado, sem autoridade de regra. Separar por autor e revisão, deduplicar e consolidar notas antigas no arquivo. A escrita confirma durabilidade antes de responder. A organização e o espelho ficam com o Backstage. Nunca concatenar todas as notas ao resumo anterior em cada chamada.
- **Síntese.** Evoluir L1 para objetivo/restrições em 3, L2/L3 para evidências e resultados em 4. Consolidar somente o delta do prefixo com síntese anterior válida. Não depender de um modelo para reconstruir índices, operações ou contagem de tentativas. Dividir por grupos e, para evidência individual enorme, fragmentar só a cópia enviada à sumarização com ID e sequência. Verificar encerramento completo, referências, limites locais de stream e redução final. O [adapter de assinatura](../../internal/adapters/providers/openai/subscription/protocol.go) remove `max_output_tokens`. A proteção local deve funcionar mesmo sem o limite remoto. Manter suporte a Unicode acima de 5.000 bytes.

## Arquivo, índice e recuperação progressiva

A fonte de verdade continua sendo o histórico durável do Y e os registros de produto do Opera. Mover um trecho significa retirá-lo da projeção ativa após garantir sua recuperação. A remoção de um arquivo temporário nunca pode apagar a única cópia. Esta mudança economiza contexto de inferência. O armazenamento durável pode continuar crescendo.

| Dado | Conteúdo e responsabilidade |
|---|---|
| Manifesto versionado | Uma revisão por workspace, sessão, linhagem e, quando privado, run. Contém versão de formato, base, ponta, fronteira, digest, contador, regras, tarefa, síntese, referência ao índice e notas consumidas. Publicar o ponteiro por CAS. |
| Segmento imutável | ID opaco estável dentro do escopo, origem durável exata, intervalo, digest, versão da sanitização, tipo, termos, título e referências a operações. Nunca apontar só para um checkpoint mutável. Reutilizar fonte estável ou persistir o trecho necessário antes de avançar a cobertura. |
| Índice durável | Páginas incrementais de descritores e termos sanitizados por sessão. Indexar texto pesquisável, inclusive o fim dos resultados. No prompt, selecionar entradas relevantes à tarefa e recentes dentro do orçamento, com total omitido. |
| Arquivo temporário | Cache por segmento sob dados privados do Opera, separado do workspace e de `context.md`. Pasta 0700 e arquivos 0600 onde suportado, equivalentes no Windows. Escrita atômica, digest, descarte por quota e limpeza de órfãos na abertura ou fechamento. Só remover cache próprio. |
| Espelho | `context.md` continua uma visão humana reparável derivada da revisão publicada. Não serve como índice de autorização nem contém caminhos privados do cache. |

**Uma ferramenta proposta, `session_context_read`**, registrada no pack existente de contexto. O modelo recebe instruções curtas junto ao índice quando a ferramenta está autorizada.

```json
{"action":"search","query":"database is locked","limit":5}
{"action":"read","id":"seg_82","cursor":"…","limit":1000}
```

- Busca textual por termos ou frase no índice completo autorizado. Resultado com ID, título, origem, excerto e próximo cursor. Consulta vazia lista o índice paginado. Leitura sem cursor começa no início. Páginas com texto original sanitizado, intervalo, proveniência, indicação de corte e cursor opaco vinculado à consulta, escopo e revisão. Proposta inicial de até 10 resultados ou 2.000 tokens por página, sujeitos ao espaço disponível e ao limite de bytes do produto. Sem espaço, retornar erro pequeno acionável.
- O handler obtém workspace, run e sessão do runtime e verifica perfil, política, geração e escopo antes da busca e leitura. Nunca aceita caminho, SQL, sessão escolhida pelo modelo ou IDs de operação arbitrários. Aplicar as mesmas restrições a excertos e resultados. Não expor raciocínio privado, credenciais, logs internos, aprovações reutilizáveis ou anexos binários. Dados recuperados continuam históricos. Citação de imagem mantém referência e disponibilidade, sem prometer interpretação visual.
- Reutilizar [arquivo de saídas](../../internal/core/component_tools.go) somente com vínculo à operação e autorização de leitura do conteúdo. A existência de material bruto para inspeção humana não autoriza automaticamente o modelo a vê-lo. Por padrão, limitar ao conteúdo elegível para o modelo. Tratar mídias ausentes e fontes legadas indisponíveis explicitamente.
- A ferramenta aguarda leitura ou reconstrução limitada pelo Backstage. Em cache ausente ou inválido, resolver a fonte pelo manifesto, verificar digest e regenerar sem inferência. Em origem inválida, falhar de modo observável. Manter IDs de segmentos ainda autorizados entre revisões. Cursores obsoletos orientam nova busca. A resposta entra na cauda como resultado de ferramenta. Ao envelhecer, referenciar o segmento original sem reindexar cópias recursivamente.
- Filhos recebem o contexto compartilhado permitido e sua própria tarefa e cauda. Projeções privadas e índices de irmãos permanecem isolados. Acesso a trechos da raiz requer compartilhamento explícito pelo escopo da atribuição. Um branch ganha índice próprio até a fronteira escolhida, sem conceder acesso à sessão de origem ou a mensagens posteriores.

## Pipeline do Backstage

1. **Observar.** [PrepareContext](../../internal/modules/execution/session_context.go) captura a requisição, identifica o histórico e submete uma observação imutável. O caminho síncrono aplica uma visão publicada compatível, agrega mensagens novas, hidrata e mede, reserva orçamento e envia. Com visão ausente, usar histórico íntegro se couber e a tarefa estiver representada. Nenhuma busca histórica ampla, escolha de corte, sumarização ou escrita de arquivo ocorre no hook.
2. **Programar.** Eventos de mensagem, nota, mudança de tarefa, resultado volumoso, checkpoint, troca de modelo e comando explícito acordam o [Backstage](../../internal/modules/execution/backstage.go). Pré-indexar material fechado sem retirá-lo da cauda. Atualizar tarefa e regras mesmo abaixo de 60%. Fazer síntese onerosa somente com pressão, pedido manual ou ganho justificável. Sem polling ocioso.
3. **Coordenar.** Manter dois workers por composição inicialmente e serializar por sessão ou run privado. Coalescer observações substituíveis. Não perder comandos manuais, leituras ou confirmações de gravação. Priorizar bloqueios de inferência e leituras com fila limitada e justiça entre sessões. Um job não espera outro na própria fila. Transformar a espera atual de `Compact` pela lane em exclusão pelo próprio agendamento. Não manter lock durante I/O ou inferência.
4. **Preparar.** O worker determina o corte, grava segmentos recuperáveis, atualiza índice e projeções, consolida e mede a proposta inteira. Cobrar cada inferência, inclusive retry, no orçamento de trabalho e em accounting. Reservar o primeiro plano antes do trabalho opcional. Se falhar, manter a última revisão válida e registrar causa sanitizada.
5. **Publicar.** Revalidar workspace, ramo, ponta, digest do prefixo, revisão das notas e tarefa, modelo, política e geração relevante. Com append compatível, manter o sufixo vivo e medir novamente. Em divergência descartar ou recalcular. Gravar segmentos e páginas imutáveis antes do CAS do manifesto. Só revisões publicadas ficam disponíveis para leitura. A projeção ativa é privada até o run principal concluir e ganhar a ponta. Nunca promover material de um filho por acidente.
6. **Consumir.** Requisição acima do teto aguarda trabalho urgente com cancelamento, prazo e progresso verificável. Remedir antes de enviar. Não insistir na mesma revisão sem ganho. Chat segue responsivo enquanto houver espaço. Headless aguarda trabalho final conforme contrato atual. Comandos explícitos aguardam o resultado real do worker e propagam falhas. Fechamento interrompe admissão, cancela e drena antes dos providers e stores. Após crash, retomar somente pela entrada de execução autorizada, sem repetir efeitos.

## Histórico, migração e compatibilidade

- Automática mantém o transcript Y. Para a manual, preservar o contrato de [ADR 013](../../docs/adr/013-session-context-compaction.md) com arquivo recuperável e reescrita para marcador de resumo **mais cauda**, após publicar o acesso ao original. Adaptar `archive.markdown`, `matchesRewrite`, o caminho de retry com uma mensagem e `RewrittenPrefix`. Validar identidade do marcador, fronteira e digest da cauda. A cobertura reescrita substitui apenas o marcador. Não contar a cauda duas vezes. Preservar replay do resultado e journal prepared → published → committed.
- `/compact` sem prefixo novo retorna informação sem custo de modelo. Distinguir de retomada de commit pendente e da reescrita manual de prefixo já resumido automaticamente, que reutiliza a síntese válida. Recusar proposta que aumente a entrada útil. `ForkSummary` sem prefixo cria cópia íntegra isolada e informa que não houve redução. [Fork e ForkSummary](../../internal/modules/execution/session_branch.go) preservam origem, limite histórico, reset de grants e operações. Inspeção offline permanece sem provider. Comando explícito que exija inferência deve usar composição de execução com Backstage.
- Ler registros antigos sem alteração destrutiva. Em automática antiga que cobriu tudo, reconstruir a cauda do original e regenerar a síntese apenas do prefixo. Em manual antiga, consultar arquivo e fronteira duráveis, inclusive cadeias de compactações. Se só houver resumo legado, identificar lacuna, preservar o disponível e construir a garantia a partir das mensagens verificáveis. Nunca fabricar detalhes. Recuperar journals antigos antes de converter.
- Compatibilizar a geração do pack ao adicionar a ferramenta, mantendo checkpoints com aprovação pendente na geração anterior. Não anunciar referências inacessíveis. Se o perfil não permitir leitura, manter o comportamento seguro sem depender de recuperação indisponível. Não liberar a nova projeção para uma execução que precise da ferramenta e não possa usá-la.
- Implantar por leitura dupla e produção paralela de candidatos sem ativá-los inicialmente. Usar somente contagem e seleção determinísticas nessa comparação. Ativar após validar as invariantes. Reversão mantém fontes, arquivos duráveis e leitor dos dois formatos. Não voltar um binário incapaz de ler novos checkpoints. Documentar migração antes da primeira escrita nova.

## Entrega e evidência

| Etapa | Depende de |
|---|---|
| [01 · Definir fontes e identidade do histórico](issues/01-contrato.md) | — |
| [02 · Selecionar cauda íntegra por orçamento](issues/02-cauda.md) | 01 |
| [03 · Unificar agendamento e ciclo de vida](issues/03-backstage.md) | 01 |
| [04 · Persistir manifesto e reconstruir segmentos](issues/04-arquivo.md) | 02, 03 |
| [05 · Expor busca e leitura paginada](issues/05-leitura.md) | 04 |
| [06 · Organizar regras, tarefa, notas e síntese](issues/06-camadas.md) | 02, 03, 04 |
| [07 · Aplicar a visão nas inferências e continuações](issues/07-integracao.md) | 05, 06 |
| [08 · Migrar compactação manual e branches](issues/08-historico.md) | 07 |
| [09 · Avaliar fidelidade, custo e liberar a mudança](issues/09-avaliacao.md) | 08 |

A implementação pode desenvolver 02 e 03 em paralelo após o contrato. Busca e organização também podem avançar em paralelo após a persistência. Ativar a projeção somente após integrar e validar caminhos antigos e novos.

### Matriz de avaliação

| Cenário | Evidência exigida |
|---|---|
| Conversas curtas, 20 mil exatos e múltiplas compactações | Igualdade das mensagens protegidas, inclusive ordem, IDs e pares. Cobertura sem buracos, sem duplicar prefixo e sem compactar de novo sem progresso. |
| 64 mil, janela reduzida e retorno à maior | Gatilho e teto distintos, aviso visível antes de reduzir e recuperação do sufixo ampliado. |
| Erro no meio e no fim de logs, correção de requisito, regra revogada e tarefa reaberta | Busca alcança a evidência, fonte verificável, regra antiga inativa, tentativa correta, conclusão rejeitada fora dos resultados aceitos. |
| Crash, reinício, branch, disputa de ponta, aprovação e cache perdido | Mesma projeção recuperável ou lacuna explícita, nenhuma operação repetida, zero acesso cruzado. |
| Streaming truncado, quota esgotada, falha de escrita ou provider | Sem publicação parcial, sem loop, falha urgente acionável e custo contabilizado. |

Usar fixtures sintéticas com fatos conhecidos no início, meio e fim, inclusive após 1, 3 e 10 ciclos. Comparar a base do Opera com a proposta sobre o mesmo histórico. Registrar por ciclo tokens por camada, estimativa versus uso quando disponível, ganho líquido, custo de inferências e leituras, tamanho do índice e cache, espera de fila, tempo bloqueado p50/p95 e taxa de acerto da busca. Separar fidelidade literal da cauda, disponibilidade via busca e qualidade da resposta do modelo. Provedores simulados comprovam mecânica. Para qualidade semântica, avaliação separada com respostas reais autorizadas, perguntas fixas e revisão de precisão, omissões e contradições.

O Pi (`packages/coding-agent/src/core/compaction/compaction.ts`) inspira a fronteira explícita por tokens. O Codex inspira a validação de trabalho assíncrono e preservação do sufixo vivo. A proposta mantém as garantias de [linhagem e recuperação](../../docs/adr/013-session-context-compaction.md) e [supervisão](../../docs/adr/016-delegation.md) do Opera. Os benchmarks locais são referências de implementação. Não há dados de desempenho comparáveis nesta etapa.

## Adendo — Cauda protegida dinâmica (aprovado em 2026-12-19)

A meta fixa de 20.000 tokens descrita acima foi substituída pela regra dinâmica aprovada: **`max(20.000, 10% da janela operacional de contexto)` tokens estimados** (por exemplo: 20.000 em janelas de 64k–200k; 40.000 em 400k; 100.000 em 1M). O gatilho preventivo de 60%, os limites de entrada e o comportamento de aviso explícito (`tail_reduced`, `emergency_archive`, `window_blocked`) permanecem inalterados.

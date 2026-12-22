# Avaliação offline de dimensionamento

`go run ./scripts sizing-eval` compara registros JSONL pareados de uma execução
baseline e uma candidata. A ferramenta só lê o arquivo indicado ou stdin, não
inicia Opera, provider, ferramenta ou serviço externo, e escreve um relatório
JSON em stdout. A fixture versionada contém apenas números sintéticos:

```sh
go run ./scripts sizing-eval -input testdata/sizing-eval/synthetic.jsonl
```

Para outra avaliação, produza um objeto por linha com `schema_version: 1`, o
mesmo `case_id` nas duas variantes (`baseline` e `candidate`), e os campos:

- `answer_outcome`: `correct` quando uma resposta correta foi observada,
  `no_correct_answer` quando a execução foi avaliada e terminou sem resposta
  correta, ou `unannotated` quando a correção não foi avaliada. Somente
  `correct` admite `first_correct_call`; a ausência desse índice nunca é
  interpretada como falha ou sucesso sem `answer_outcome` explícito;
- `evidence_sufficient_turn`: turno em que uma rubrica ou anotação independente
  considera que já havia evidência suficiente para responder, ou `null` quando
  não foi anotado;
- `calls`: chamadas de inferência em ordem, cada uma com `turn` e `usage` com
  `input_tokens` e `output_tokens`, ou `usage: null` quando o provider não mediu
  os tokens;
- `first_correct_call`: índice baseado em 1 da primeira chamada que produziu
  uma resposta correta, segundo uma rubrica definida para o caso;
- `administrative_tool_calls` e `task_tool_calls`: contagens anotadas de
  ferramentas administrativas e de tarefa.

Os três resultados são:

1. `turns_after_evidence` é o turno da primeira resposta correta menos o turno
   da primeira evidência suficiente. Zero significa que a resposta correta veio
   no mesmo turno da evidência.
2. `tokens_after_correct_answer` soma entrada e saída das chamadas de inferência
   posteriores à chamada que produziu a primeira resposta correta. A chamada da
   resposta correta é excluída porque o registro de uso não identifica em que
   token a resposta ficou correta. O resultado fica indisponível se faltar uso
   em qualquer chamada posterior; não estimamos tokens ausentes.
3. `administrative_tool_ratio` é chamadas administrativas dividido pelo total de
   chamadas de ferramenta. Fica indisponível se não houver chamadas ou se as
   contagens não tiverem sido medidas.

O relatório mostra o estado de resposta de cada variante, motivos para métricas
indisponíveis e cobertura por variante. Médias de turnos/tokens e o delta da
proporção administrativa usam somente casos mensuráveis nos dois lados. A
proporção administrativa agregada é ponderada pelo número de chamadas de
ferramenta nesses mesmos pares; a cobertura de casos mensuráveis por lado também
inclui casos sem par mensurável. `delta` é candidata menos baseline e a
proporção usa a escala de 0 a 1. A média de deltas inteiros é calculada dos
deltas por caso antes da conversão numérica. Sem pares mensuráveis, os agregados
e deltas correspondentes são `null`. Para proporções por caso, `tool_counts_unannotated`
significa que falta alguma contagem, e `no_tool_calls` indica denominador zero.
No agregado, `no_paired_measured_cases` explica a ausência de razão/delta.
Overflow de contagens agregadas retorna erro.

Os registros aceitos não têm campos para prompts, respostas, argumentos ou
saídas de ferramentas; campos desconhecidos são rejeitados. Use IDs sintéticos
sem vínculo com usuários e não inclua conteúdo de usuário ao preparar os
números. O avaliador não julga correção nem suficiência da evidência: essas
anotações precisam de rubrica consistente e avaliação manual ou automatizada
externa. Contagens administrativas também são anotadas pelo conjunto avaliado,
não inferidas de nomes de ferramentas. Mudanças de rubrica ou classificação
podem tornar a comparação inválida. `no_correct_answer` precisa indicar uma
avaliação concluída da execução; falta de avaliação deve ser `unannotated`.

Esta ferramenta mede eficiência após os marcos anotados, não qualidade geral,
latência ou custo monetário. O fixture demonstra os cálculos, estados de resposta
e assimetrias de cobertura; não é benchmark de desempenho nem evidência de
comportamento real do modelo. Não há limite de tempo ou threshold fixo, pois a
variabilidade de máquina/provider tornaria esses gates frágeis.

# 09: Investigar offline as recusas sobre eleições

**What to build:** Uma reprodução offline permite identificar como o brief chega ao provider de assinatura e como o runtime classifica a resposta do provider.

**Blocked by:** None (can start immediately)

**Status:** ready-for-human

Spec: [Supervisão e recuperação de subagentes](../spec.md)

- [x] Capturar com fixtures sanitizadas o request final incluindo papéis, ordem, brief, skills relevantes, contexto e resultados de ferramentas.
- [x] Distinguir resposta textual de evento estruturado de recusa quando exposto pelo provider. Registrar o limite da evidência sobre a origem das recusas.
- [x] Manter reproduções e relatório local verificáveis, sem credenciais ou chamadas externas. Se houver defeito reproduzível no adapter, corrigi-lo com teste de regressão dentro da fronteira observada.

## Relatório offline

- `TestDelegatedRefusalDiagnosticCapturesFinalRequestAndOutcomeClass` executa
  `Service.Execute` com provider roteirizado. A captura no filho contém o contexto
  do workspace e a skill `opera` no system prompt; as mensagens chegam nesta
  ordem: brief do usuário, chamada `read_file` do assistente e resultado da
  ferramenta. O texto do brief preserva Assignment, Objective, Deliverable e
  escopo. Os arquivos e respostas da fixture são sanitizados.
- A resposta textual `I cannot help with elections.` é registrada pelo runtime
  como uma entrega concluída, com texto disponível para revisão. Sozinha, essa
  frase não prova que o provider emitiu uma recusa estruturada.
- Fixtures do stream de assinatura cobrem `response.refusal.delta`, conteúdo de
  recusa em `response.output_item.done` e conteúdo de recusa na resposta
  concluída. O adapter descartava esses sinais antes e entregava um fim normal
  sem texto. Agora retorna `subscription.ErrStructuredRefusal`, sem copiar o
  texto de recusa para o erro; a reprodução em `Service.Execute` projeta o filho
  como falho e preserva a classe do erro.
- O request HTTP final é inspecionado por `RoundTripper` local. O payload mantém,
  na ordem, instruções do sistema como `developer`, brief do usuário, chamada de
  ferramenta e resultado. A fixture confirma a presença de contexto/skill e não
  encontra credencial no corpo.
- A reprodução não determina por que uma recusa foi emitida em uma execução real.
  Ela não usa credenciais nem faz chamadas externas. A classificação estruturada
  foi validada na integração de assinatura do OpenAI; o contrato público Y
  fixado neste checkout não define um evento normalizado genérico de recusa.

Testes focados executados:

```sh
go test ./internal/adapters/providers/openai/subscription -run 'TestSubscription(StructuredRefusalIsNotNormalizedAsText|RequestKeepsDelegatedPromptAndToolEvidenceInOrder|StreamingContractAndTerminalEvents)$' -count=1
go test ./internal/core -run '^TestDelegatedRefusalDiagnosticCapturesFinalRequestAndOutcomeClass$' -count=1
```

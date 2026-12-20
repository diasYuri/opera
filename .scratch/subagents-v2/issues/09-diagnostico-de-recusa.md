# 09: Investigar offline as recusas sobre eleições

**What to build:** Uma reprodução offline permite identificar como o brief chega ao provider de assinatura e como o runtime classifica a resposta do provider.

**Blocked by:** None (can start immediately)

**Status:** ready-for-agent

Spec: [Supervisão e recuperação de subagentes](../spec.md)

- [ ] Capturar com fixtures sanitizadas o request final incluindo papéis, ordem, brief, skills relevantes, contexto e resultados de ferramentas.
- [ ] Distinguir resposta textual de evento estruturado de recusa quando exposto pelo provider. Registrar o limite da evidência sobre a origem das recusas.
- [ ] Manter reproduções e relatório local verificáveis, sem credenciais ou chamadas externas. Se houver defeito reproduzível no adapter, corrigi-lo com teste de regressão dentro da fronteira observada.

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
- Fixtures do stream cobrem `data:` sem espaço, múltiplos campos `data` no mesmo
  evento, recusa antes/depois do terminal, `[DONE]`, `response.incomplete`, quota,
  frames truncados e cancelamento HTTP. O adapter observa apenas frames SSE
  completos, para ao receber `[DONE]` e só retorna
  `subscription.ErrStructuredRefusal` quando o sinal precede um resultado
  concluído entregue pelo SDK. Incompleto, falha de quota, cancelamento e
  interrupção preservam seus próprios resultados.
- Erros de leitura preservam `context.Canceled` e `context.DeadlineExceeded`; os
  demais erros recebem diagnóstico sanitizado sem o texto original. O stream
  serializa chamadas concorrentes a `Next`, sincroniza o terminal e preserva
  `ErrStreamClosed` depois de `Close`, mesmo após um evento final.
- `TestCompletedStreamPreservesContextErrorsOverObservedBodyError` verifica que
  cancelamento e deadline do caller e do SDK prevalecem sobre um erro de leitura
  já registrado. `TestCompletedStreamDeadlineCanExpireWhileAnotherNextIsBlocked`
  verifica que um segundo `Next` retorna seu deadline enquanto outra leitura do
  SDK ainda está bloqueada.
- `TestSubscriptionNextAfterCloseReturnsStreamClosed` verifica que `Close`
  prevalece sobre contexto já cancelado. `TestCompletedStreamKeepsEventDeliveredDuringLateCancellation`
  verifica que um evento terminal consumido pelo SDK é processado mesmo quando o
  contexto cancela na mesma fronteira, incluindo a classificação de recusa.
- `TestDelegatedSubscriptionRequestCapturesScopeToolsAndCompaction` executa uma
  delegação real por `Service.Execute`; somente o filho passa pelo adapter de
  assinatura e um `RoundTripper` local captura o corpo HTTP já transformado. As
  três requisições registram o objetivo, o escopo declarado de leitura, a
  correlação `read-call|read-item` entre chamada e resultado, o resumo de
  compactação e a requisição retomada sem o payload grande original. O marcador
  da credencial não aparece em nenhum corpo. Todas as respostas vêm de fixtures.
- `TestSubscriptionRequestKeepsDelegatedPromptAndToolEvidenceInOrder` mantém
  cobertura isolada da transformação do adapter: papéis e ordem do input,
  namespace da ferramenta, contexto/skill e ausência do marcador de credencial.
- A reprodução não determina por que uma recusa foi emitida em uma execução real.
  Ela não usa credenciais nem faz chamadas externas. A classificação estruturada
  foi validada na integração de assinatura do OpenAI; o contrato público Y
  fixado neste checkout não define um evento normalizado genérico de recusa.

Validação executada com Go 1.27.4, dependências locais (`GOPROXY=off`) e as tags
fixadas pelo projeto:

```sh
GOTOOLCHAIN=go1.27.4 GOWORK=off CGO_ENABLED=0 GOFLAGS=-tags=feature_lsp,feature_wasm_ext GOPROXY=off go test -count=1 ./internal/adapters/providers/openai/subscription ./internal/core
GOTOOLCHAIN=go1.27.4 GOWORK=off CGO_ENABLED=1 GOFLAGS=-tags=feature_lsp,feature_wasm_ext GOPROXY=off go test -race -count=1 ./internal/adapters/providers/openai/subscription
rtk proxy make check
rtk proxy make lint
rtk proxy git diff --check
```

Os testes de pacote, o teste com `-race`, `make lint` e `git diff --check`
passaram nesta revisão. O `make check` passou na revisão integrada anterior. O
ticket permanece `ready-for-agent` para integração e revisão no branch de
integração.

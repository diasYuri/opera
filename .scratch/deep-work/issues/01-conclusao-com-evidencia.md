# 01: Exigir evidência para concluir uma correção local

**What to build:** Quando o usuário pede uma correção substancial, o Opera ativa o trabalho profundo, apresenta os critérios obrigatórios e só confirma a resolução após verificar o comportamento no ponto de entrada normal. A regra funciona mesmo quando a raiz trabalha sozinha.

**Blocked by:** None (can start immediately)

**Status:** done

Spec: [Trabalho profundo para agentes do Opera](../spec.md)

- [x] Um pedido substancial em português ativa o contrato durável. Um pedido pontual equivalente em linguagem natural mantém o fluxo simples.
- [x] Uma resposta plausível, uma alegação de check ou uma tentativa de concluir uma task ancestral por propagação automática deixa critérios sem evidência em aberto.
- [x] Após corrigir o defeito e demonstrar o resultado integrado, a raiz conclui e a inspeção mostra quais critérios foram verificados.
- [x] Uma sessão criada sob o contrato legado mantém sua regra ao ser retomada. Exercitar o fluxo com `Service.Execute` e provider roteirizado.

## Validação

Validação pela composição real em `TestSubstantialCorrectionRequiresObservedWork`, `TestPointCorrectionKeepsOrdinaryCompletion`, `TestTaskAncestorCannotCompleteWithoutWorkEvidence` e `TestResumeDoesNotUpgradeAnExistingOrdinaryRun`.

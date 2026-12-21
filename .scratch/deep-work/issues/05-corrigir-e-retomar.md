# 05: Corrigir lacunas e retomar na mesma sessão

**What to build:** O pai conserva entregas aproveitáveis e consegue resolver as lacunas por nova tentativa, transferência ou replanejamento. Quando faltar capacidade para continuar, o usuário recebe um resultado incompleto e retomável.

**Blocked by:** 02 · Preservar o escopo ao decompor e replanejar, 04 · Delegar critérios e revisar a tentativa vigente

**Status:** done

Spec: [Trabalho profundo para agentes do Opera](../spec.md)

- [x] A correção referencia critério, lacuna e tentativa vigente. Evidência aproveitável permanece consultável conforme a autorização, e uma entrega atrasada não altera o aceite da tentativa atual.
- [x] Orçamento esgotado ou acesso indisponível produz estado incompleto, resultado aproveitável e indicação do trabalho restante na resposta e na inspeção.
- [x] Retomar a mesma sessão recupera critérios, aceites e evidências vigentes, inclusive após compactação, e continua pelas lacunas sem repetir efeitos já realizados.
- [x] Aprovações e efeitos pendentes ou incertos mantêm seu alvo e regras de reconciliação. Cancelamento explícito não dispara retry automático.

## Validação

`TestOpenWorkCriteriaSurviveExplicitResume`, `TestAuditRejectsFourSamplesAndResumesToVerifiedReview` e `TestWorkBudgetExhaustionReportsOpenCriteria` cobrem resultado incompleto e retomada. `TestDelegationRecoveryAfterCompactionRejectsTwiceAndTakesOver` e os testes de aprovação e efeito incerto continuam no gate.

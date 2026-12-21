# 02: Preservar o escopo ao decompor e replanejar

**What to build:** O usuário pode acompanhar as obrigações originais mesmo quando a raiz divide uma task, redistribui trabalho ou revisa o plano.

**Blocked by:** 01 · Exigir evidência para concluir uma correção local

**Status:** done

Spec: [Trabalho profundo para agentes do Opera](../spec.md)

- [x] O plano revisado mantém o vínculo entre cada obrigação e a união de seus critérios derivados.
- [x] O runtime recusa uma revisão que remova, torne opcional ou aceite antecipadamente uma obrigação vigente.
- [x] A conclusão permanece bloqueada até que cada parte obrigatória da decomposição esteja verificada.
- [x] Uma alteração de escopo feita pelo usuário aparece na inspeção como nova instrução e revisão explícita, com histórico preservado após retomada ou compactação.

## Validação

`TestWorkPlanPreservesRefinementsAndComparesChecks` mantém a obrigação e as fatias no gate. As revisões aceitam acréscimos e evidências por CAS, sem ação para apagar critérios. `TestOpenWorkCriteriaSurviveExplicitResume` confere o registro de uma instrução nova no mesmo run. O histórico fica no plano durável, fora do transcript compactado.

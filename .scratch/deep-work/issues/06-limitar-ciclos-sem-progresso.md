# 06: Interromper ciclos sem progresso

**What to build:** Se o agente insistir em concluir ou repetir ferramentas sem resolver a mesma lacuna, o Opera interrompe a repetição e informa como retomar.

**Blocked by:** 05 · Corrigir lacunas e retomar na mesma sessão

**Status:** done

Spec: [Trabalho profundo para agentes do Opera](../spec.md)

- [x] Tentativas equivalentes de conclusão retornam a lacuna concreta e, sem avanço no limite previsto, produzem resultado incompleto e retomável.
- [x] Ciclos equivalentes de ferramentas também são detectados quando o agente ainda não tentou concluir.
- [x] A nova evidência vigente, uma revisão que resolve a lacuna ou a resolução de um bloqueio reinicia a contagem pertinente.
- [x] Os testes roteirizados distinguem ciclos sem progresso de aprovação pendente, espera por filho ativo e leituras que ampliam cobertura. Duração e quantidade de chamadas não são usadas como prova de qualidade.

## Validação

`TestRepeatedWorkToolsYieldRecoverableState`, `TestOpenWorkCriteriaSurviveExplicitResume` e `TestAuditPagesProgressWithoutToolCycle` exercitam ciclos de ferramentas, conclusões repetidas e leituras com progresso. Os testes de delegação e aprovação cobrem esperas legítimas.

# 10: Reproduzir e fechar o incidente da auditoria ampla

**What to build:** O usuário que pede uma auditoria de todo o repositório recebe uma síntese baseada na cobertura observada e na verificação independente dos achados graves, ou um resultado incompleto que pode retomar pelas lacunas.

**Blocked by:** 05 · Corrigir lacunas e retomar na mesma sessão, 08 · Revalidar cobertura quando a árvore mudar, 09 · Exigir revisão independente de mudanças de alto impacto

**Status:** done

Spec: [Trabalho profundo para agentes do Opera](../spec.md)

- [x] Reproduzir o incidente com quatro entregas amostrais roteirizadas. Mesmo declaradas prontas, elas deixam a auditoria incompleta e indicam as partições ou trechos que faltaram.
- [x] A conclusão exige inventário vigente coberto e verificação independente dos achados graves. O verificador confronta um achado que descreve uma limitação aceita em ADR e registra a classificação sustentada.
- [x] Uma objeção procedente reabre os critérios afetados e a síntese espera a nova verificação. Achados verificados, hipóteses e limitações aparecem com distinções claras.
- [x] Exercitar a retomada do incidente pela composição real até a síntese verificada. CLI e TUI cobrem os contratos de apresentação de progresso, estado incompleto e conclusão aplicáveis.

## Validação

`TestAuditRejectsFourSamplesAndResumesToVerifiedReview` comprova retomada da mesma sessão, cobertura integral da nova revisão e classificação do alegado P1 como limitação documentada. CLI e TUI têm cenários próprios de apresentação.

# 03: Aceitar checks alternativos equivalentes

**What to build:** Quando o ambiente impede um check previsto, o Opera pode verificar a mesma propriedade por outro método e mantém abertas as propriedades ainda sem evidência.

**Blocked by:** 01 · Exigir evidência para concluir uma correção local

**Status:** done

Spec: [Trabalho profundo para agentes do Opera](../spec.md)

- [x] Registrar na inspeção qual check ficou indisponível, por quê, qual propriedade ele avaliava e o resultado da alternativa.
- [x] A evidência alternativa vinculada à versão vigente satisfaz o critério quando demonstra a mesma propriedade sob as precondições pertinentes.
- [x] Uma compilação cruzada comprova compilação e deixa em aberto o comportamento no terminal nativo. Resultado anterior à alteração ou comando que falhou não fecha o critério.
- [x] Exercitar a alternativa válida e a insuficiente pela composição real com provider roteirizado.

## Validação

`TestWorkPlanPreservesRefinementsAndComparesChecks` cobre compilação como insuficiente, repetição equivalente do teste nativo, registro da propriedade e evidência vinculada à versão editada.

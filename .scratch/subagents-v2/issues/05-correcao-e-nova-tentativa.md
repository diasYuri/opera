# 05: Solicitar correção e iniciar nova tentativa

**What to build:** O pai encaminha o motivo da correção e autoriza nova tentativa vinculada à atribuição original.

**Blocked by:** 04 · Permitir que o pai assuma uma atribuição em uma operação

**Status:** ready-for-agent

Spec: [Supervisão e recuperação de subagentes](../spec.md)

- [ ] Nova tentativa tem contexto de correção delimitado e ID de run próprio quando houver nova execução. Retomada de checkpoint segue o Y.
- [ ] Chamadas concorrentes e repetidas admitem uma única tentativa vigente. Resultado tardio permanece histórico, e a revisão obsoleta indica a tentativa atual.
- [ ] Modelo, CLI e TUI mostram estados e ações da tentativa vigente. Orçamento, capacidade, escopo, permissões e limites de retry permanecem aplicáveis.
- [ ] Dependentes só são admitidos após aceite explícito da entrega vigente.

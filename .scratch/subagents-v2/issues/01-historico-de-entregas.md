# 01: Mostrar entregas rejeitadas como histórico

**What to build:** Após rejeitar e substituir uma entrega, o agente principal e o usuário conseguem consultar o estado de execução e a decisão de revisão, e recebem uma ação válida ao usar uma referência arquivada.

**Blocked by:** None (can start immediately)

**Status:** ready-for-agent

Spec: [Supervisão e recuperação de subagentes](../spec.md)

- [ ] Listagem, inspeção CLI, TUI e visão do modelo distinguem run concluído, entrega aceita e entrega rejeitada arquivada. Um filho arquivado jamais reaparece como legado aguardando revisão.
- [ ] Revisão repetida da mesma decisão é idempotente. Referência arquivada aponta para o histórico e para a tentativa vigente quando existir. Referência alheia preserva o isolamento da árvore.
- [ ] Uma regressão offline pelo runner cobre rejeição, novo plano, listagem, revisão obsoleta e exclusão da evidência rejeitada da síntese. Preservar acesso e contratos da geração legada.

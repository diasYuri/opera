# 08: Recuperar a atribuição vigente após queda do processo

**What to build:** O usuário retoma uma árvore com tentativas substituídas, trabalho interrompido ou evidências disponíveis, pelo fluxo normal de retomada.

**Blocked by:** 05 · Solicitar correção e iniciar nova tentativa

**Status:** ready-for-agent

Spec: [Supervisão e recuperação de subagentes](../spec.md)

- [ ] Reconciliar a tentativa vigente após queda antes da admissão e após checkpoint concluído. Preservar exclusão por run, CAS, evidência, cancelamento e limites de recuperação.
- [ ] Cobrir efeito entre execução e persistência do resultado, aprovação vinculada ao run certo, replay bloqueado e indisponibilidade da persistência.
- [ ] Usar storage durável e fixtures de gerações legadas. Inspeção e export seguem passivos, e incompatibilidade mostra uma ação possível.

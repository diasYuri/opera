# 06: Encerrar uma atribuição opcional com motivo explícito

**What to build:** O pai encerra de forma durável uma atribuição opcional e entende o que acontece com o trabalho dependente.

**Blocked by:** 04 · Permitir que o pai assuma uma atribuição em uma operação

**Status:** done

Spec: [Supervisão e recuperação de subagentes](../spec.md)

- [x] A ação registra autor e motivo, é idempotente e aparece na supervisão. Distinguir abandono de aceite e cancelamento de run.
- [x] Dependentes respeitam as decisões do plano, com bloqueio observável quando o pré-requisito continua necessário.
- [x] Preservar autorização, drenagem e reconciliação de efeitos pendentes antes de substituir trabalho. Cobrir por fluxo público.

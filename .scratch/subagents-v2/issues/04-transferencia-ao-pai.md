# 04: Permitir que o pai assuma uma atribuição em uma operação

**What to build:** O agente principal assume uma atribuição rejeitada ou bloqueada, mantendo sua identidade lógica, histórico e dependências em uma única transição observável.

**Blocked by:** 01 · Mostrar entregas rejeitadas como histórico, 02 · Devolver o controle ao pai quando um filho falha

**Status:** ready-for-agent

Spec: [Supervisão e recuperação de subagentes](../spec.md)

- [ ] A ferramenta valida o pai, a atribuição, a versão e a tentativa. A transferência é idempotente, não revive a execução anterior e não libera dependências sem aceite.
- [ ] Modelo, CLI e TUI exibem o novo responsável, a tentativa vigente e o histórico. Uma conclusão tardia não interfere na decisão.
- [ ] Registrar no ADR 016 a evolução da identidade entre tentativas. Preservar IDs persistidos, gerações legadas e bloqueio por efeitos pendentes ou incertos.
- [ ] Demonstrar transferência e aceite pelo fluxo de execução com provider roteirizado.

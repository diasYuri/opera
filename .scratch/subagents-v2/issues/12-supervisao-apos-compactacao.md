# 12: Recuperar o estado da delegação após compactação

**What to build:** Após compactar ou retomar, o pai consegue recuperar a revisão vigente e concluir o cenário original de duas entregas rejeitadas.

**Blocked by:** 03 · Preservar as leituras autorizadas do pai após uma rejeição, 05 · Solicitar correção e iniciar nova tentativa, 06 · Encerrar uma atribuição opcional com motivo explícito, 08 · Recuperar a atribuição vigente após queda do processo, 11 · Apresentar entregas estruturadas para revisão

**Status:** ready-for-agent

Spec: [Supervisão e recuperação de subagentes](../spec.md)

- [ ] Projetar o plano atual de registros duráveis, preservar aceites, rejeições e ações válidas, e retirar tentativas substituídas da revisão e síntese.
- [ ] Regressão completa pelo runner com provider roteirizado. Rejeitar duas entregas inadequadas, recuperar o plano após compactação, assumir trabalho, ler os diffs autorizados e concluir sem aceitar as recusas.
- [ ] Preservar contexto privado e compatibilidade de gerações. Confirmar consistência entre consulta do modelo, inspeção e TUI.

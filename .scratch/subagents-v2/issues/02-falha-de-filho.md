# 02: Devolver o controle ao pai quando um filho falha

**What to build:** Uma falha definitiva do filho vira bloqueio acionável, permitindo ao agente principal seguir pela ferramenta de supervisão e replanejar.

**Blocked by:** None (can start immediately)

**Status:** done

Spec: [Supervisão e recuperação de subagentes](../spec.md)

- [x] Um provider roteirizado faz um filho falhar de forma determinística quando o pai tenta concluir. O pai recebe um novo turno, identifica atribuição e motivo e continua sem aceitar falsa evidência.
- [x] A espera e a supervisão mostram o estado terminal apropriado. Erros do supervisor ou persistência continuam erros.
- [x] Preservar cancelamento explícito, aprovações pendentes, limite de recuperação transitória e bloqueio por efeito incerto.

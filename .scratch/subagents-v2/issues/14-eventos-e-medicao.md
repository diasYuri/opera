# 14: Diagnosticar o ciclo da delegação com eventos locais

**What to build:** O usuário ou mantenedor reconstrói admissão, entrega, revisão e recuperação da árvore a partir de eventos locais sanitizados.

**Blocked by:** 07 · Interromper ciclos sem progresso, 08 · Recuperar a atribuição vigente após queda do processo, 11 · Apresentar entregas estruturadas para revisão

**Status:** done

Spec: [Supervisão e recuperação de subagentes](../spec.md)

- [x] Correlacionar pelas identidades públicas do plano, atribuição, tentativa e run. Representar admissão, rejeição, aceite, transferência, espera, bloqueio e resolução.
- [x] Inspecionar e exportar sem acionar providers ou runs e sem expor prompts, mensagens privadas ou credenciais.
- [x] Usar cenários offline equivalentes para comparar tempo, espera, sobreposição, tokens, aceite e retrabalho entre execução local e delegada.

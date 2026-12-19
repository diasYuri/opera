# 07: Interromper ciclos sem progresso

**What to build:** O Opera identifica repetições sem avanço e oferece ao pai uma saída recuperável enquanto permite que tarefas úteis prossigam.

**Blocked by:** 05 · Solicitar correção e iniciar nova tentativa

**Status:** ready-for-agent

Spec: [Supervisão e recuperação de subagentes](../spec.md)

- [ ] Reproduzir repetição do mesmo erro, revisão obsoleta, replanejamento equivalente e entregas inválidas. Aplicar os parâmetros iniciais da spec e apresentar ações válidas.
- [ ] Espera por filho ativo é orientada por evento, preserva capacidade e cancela corretamente. Aprovação pendente ou progresso verificável evita falsa detecção.
- [ ] Expor diagnóstico recuperável pelas superfícies operacionais e cobrir a política com provider roteirizado e controle determinístico de eventos.

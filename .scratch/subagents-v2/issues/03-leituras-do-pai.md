# 03: Preservar as leituras autorizadas do pai após uma rejeição

**What to build:** O pai verifica contratos e diffs necessários à integração mesmo quando uma atribuição local é rejeitada ou substituída.

**Blocked by:** None (can start immediately)

**Status:** ready-for-agent

Spec: [Supervisão e recuperação de subagentes](../spec.md)

- [ ] Reproduzir a leitura Git com vários caminhos depois de retirar uma atribuição local. As leituras autorizadas para o próprio run continuam disponíveis.
- [ ] Um pai que também é filho respeita os limites da atribuição superior e o Guard mantém o modo, perfil, política e aprovações. Usar a semântica publicada dos argumentos das ferramentas Git.
- [ ] Escritas e efeitos continuam passando pelo Guard e pela coordenação de concorrência. Cobrir leituras e escritas concorrentes com um filho ativo.

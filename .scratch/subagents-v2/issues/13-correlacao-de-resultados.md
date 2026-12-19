# 13: Correlacionar chamadas e resultados na TUI

**What to build:** A TUI diferencia chamadas ainda pendentes de chamadas concluídas quando recebe eventos fora de ordem.

**Blocked by:** None (can start immediately)

**Status:** ready-for-agent

Spec: [Supervisão e recuperação de subagentes](../spec.md)

- [ ] Reproduzir o indicador without result com eventos de conclusão disponíveis, incluindo correlação por run e chegada atrasada ou duplicada.
- [ ] Uma atualização obsoleta não apaga o resultado vigente. Semântica dos estados continua legível por texto.
- [ ] Preservar teclado, foco, resize, Unicode/ANSI, NO_COLOR vazio e acessibilidade. Validar PTY ou ConPTY conforme disponível.

# 10: Entregar ao filho um brief verificável

**What to build:** O filho recebe o objetivo relevante, critérios, escopo, ferramentas disponíveis e evidências autorizadas para executar sua atribuição.

**Blocked by:** None (can start immediately)

**Status:** done

Spec: [Supervisão e recuperação de subagentes](../spec.md)

- [x] Demonstrar o brief recebido pela via normal usando provider roteirizado. Preservar o objetivo e as evidências aceitas necessárias dentro do orçamento.
- [ ] Verificar isolamento dos segmentos privados e de irmãos, acesso à raiz mediante concessão explícita, e identidade de sessão de navegador e de aprovações. *(Isolamento de páginas, cookies e ciclo de vida do navegador pendente no ADR 015; demais itens verificados.)*
- [x] Preservar gerações de ferramentas e skill nos checkpoints e a comunicação autorizada no quadro.

> A identidade da sessão de execução do Opera e o vínculo das aprovações ao run foram verificados. O isolamento de páginas e cookies por agente e o ciclo de vida das sessões de navegador permanecem pendentes no ADR 015. O ID da sessão de execução do Opera, por si só, é insuficiente para verificar o isolamento do navegador.

Referência: [docs/adr/015-browser-session-ownership.md](../../../docs/adr/015-browser-session-ownership.md)

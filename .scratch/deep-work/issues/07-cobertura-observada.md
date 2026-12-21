# 07: Medir cobertura de auditoria pelo conteúdo entregue

**What to build:** Num pedido explícito de auditoria ampla, o Opera inventaria a árvore de trabalho Git, distribui partições delimitadas e mostra quais arquivos e trechos da versão inventariada chegaram aos agentes.

**Blocked by:** 04 · Delegar critérios e revisar a tentativa vigente

**Status:** done

Spec: [Trabalho profundo para agentes do Opera](../spec.md)

- [x] O inventário inclui texto rastreado e texto novo não ignorado, incluindo mudanças locais. Binários, links simbólicos e caminhos fora do workspace ficam excluídos.
- [x] A união das partições cobre o inventário e cada parte tem responsável explícito.
- [x] A cobertura referencia a versão do arquivo e os trechos efetivamente entregues. Listagem, busca, chamadas com falha ou metadados anteriores ao truncamento não contam. Trechos entregues por paginação autorizada podem compor a cobertura.
- [x] A inspeção mostra cobertura e lacunas, incluindo arquivos inacessíveis. A composição real mantém a auditoria em aberto enquanto a evidência de cobertura é insuficiente.

## Validação

`TestAuditRejectsFourSamplesAndResumesToVerifiedReview` usa árvore Git com fonte rastreada e modificada, arquivos novos, arquivo ignorado, binário e link. `TestAuditPagesProgressWithoutToolCycle` comprova cobertura por páginas reais.

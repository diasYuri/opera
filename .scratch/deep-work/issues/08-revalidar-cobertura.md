# 08: Revalidar cobertura quando a árvore mudar

**What to build:** Antes de fechar a auditoria, o Opera identifica alterações no inventário e atualiza apenas os critérios afetados.

**Blocked by:** 02 · Preservar o escopo ao decompor e replanejar, 07 · Medir cobertura de auditoria pelo conteúdo entregue

**Status:** done

Spec: [Trabalho profundo para agentes do Opera](../spec.md)

- [x] Alterar um arquivo invalida os trechos da versão anterior desse arquivo. Cobertura dos demais arquivos permanece disponível.
- [x] Adicionar um arquivo elegível cria uma lacuna. Remover um arquivo atualiza o inventário com registro da mudança e sem registrar leitura fictícia.
- [x] A raiz pode encaminhar a lacuna à partição responsável ou reorganizar a partição preservando o escopo.
- [x] Após retomada, a composição real reaproveita evidência vigente e impede a conclusão enquanto faltar cobertura das versões atuais.

## Validação

`TestAuditRejectsFourSamplesAndResumesToVerifiedReview` altera, adiciona e remove arquivos. A inspeção registra as mudanças, a raiz delega novamente só os arquivos afetados e o gate reaproveita a cobertura vigente.

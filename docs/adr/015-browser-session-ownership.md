# ADR 015 — Sessões de navegador isoladas por agente

Status: aceita para orientar a implementação. A capacidade ainda não está disponível.

O Opera será responsável por identificar, listar e encerrar as [sessões de navegador](../../GLOSSARY.md) de cada agente, independentemente da integração. O usuário precisa poder interromper a automação sem pedir ao modelo que execute outra ferramenta, inclusive quando uma página autenticada está aberta.

## Alternativas consideradas

- **Expor apenas ferramentas MCP genéricas** reduz o trabalho de integração, mas a conexão com um servidor não identifica, por si só, quais páginas pertencem a cada agente nem garante que possam ser encerradas separadamente. MCP continua possível como transporte se a integração cumprir o contrato do Opera.
- **Compartilhar um navegador pessoal ou uma sessão entre agentes** facilita continuar um fluxo autenticado, mas expõe dados de navegação e permite que um agente mude a página em que outro pretende agir. Aceitamos o custo de ambientes temporários separados e a impossibilidade de delegar um login já realizado.

## Consequências

A sessão principal pode atravessar pedidos na conversa ativa. Fecha ao cancelar o pedido principal, trocar de conversa ou sair do chat. Cada subagente recebe uma sessão própria, sem herdar páginas, cookies ou aprovações, e a perde ao terminar ou ser cancelado. O isolamento não impede que agentes alterem os mesmos dados no servidor.

O componente de automação tem ciclo de vida próprio na [composição do Opera](009-core-y-and-cohesive-modules.md). A integração deve liberar cada sessão no fim de seu uso, sem depender do [fechamento da composição](001-harness-lifecycle.md). Retomar o histórico não restaura o navegador. Fechar uma sessão não desfaz efeitos enviados nem autoriza [repetir operações incertas](003-persistence-recovery.md).

A escolha da integração permanece aberta. Os [critérios da primeira versão](../../.agents/discovery/dsh/browser-computer-automation.md) orientam sua avaliação.

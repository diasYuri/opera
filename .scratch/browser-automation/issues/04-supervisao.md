# 04: Supervisionar páginas e sessões com /browser

**What to build:** Dar ao usuário controle direto da navegação nos dois modos de chat, inclusive durante um pedido. Permitir que o agente gerencie abas e continue na mesma página em uma mensagem posterior.

**Blocked by:** 03: Abrir e observar uma página no chat

**Status:** ready-for-agent

Histórias da especificação: 9, 11, 12, 13, 14, 24, 26.

- [ ] Pela entrada real do chat padrão e acessível, listar identificadores inequívocos, agente, estado e origem, sem credenciais, caminho, parâmetros ou fragmento. O modo acessível permanece textual e append-only.
- [ ] Abrir e alternar abas sob a política efetiva. Pelo comando, fechar uma página, uma sessão ou todas sem consultar o modelo, inclusive com uma ação em espera. Confirmar que recursos não selecionados continuam ativos.
- [ ] Descartar respostas tardias e impedir que o mesmo pedido reabra automaticamente o recurso fechado. Exibir falha quando não houver confirmação do encerramento.
- [ ] Concluir um pedido conserva a página na conversa ativa. Trocar de conversa encerra a sessão e o trabalho dependente. Retomar o histórico não recria páginas, cookies ou conexões.

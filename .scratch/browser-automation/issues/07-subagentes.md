# 07: Delegar testes a subagentes isolados

**What to build:** Permitir que o agente principal e dois subagentes investiguem páginas distintas da mesma aplicação, com supervisão por agente e sem compartilhar navegação viva.

**Blocked by:** 04: Supervisionar páginas e sessões com /browser

**Status:** ready-for-agent

Histórias da especificação: 10, 11, 13, 15, 16, 21, 24.

- [ ] Demonstrar três sessões independentes sem herança de páginas, cookies, login ou aprovações. Uma aprovação do principal não libera a ação de um filho. Não atribuir ao isolamento de sessões proteção contra alterações comuns no servidor.
- [ ] Nos dois modos do chat, identificar cada agente e fechar somente sua página ou sessão, verificando continuidade das demais. Encerrar todas funciona também durante esperas.
- [ ] Concluir ou cancelar um subagente encerra somente seus recursos. Cancelar o principal, trocar de conversa ou sair interrompe o trabalho dependente e encerra as sessões correspondentes.
- [ ] Descartar eventos obsoletos sem reabrir sessões nem misturar observações entre agentes. Não disponibilizar login manual a subagentes.

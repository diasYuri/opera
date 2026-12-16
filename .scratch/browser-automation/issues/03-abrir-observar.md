# 03: Abrir e observar uma página no chat

**What to build:** Após as duas provas favoráveis, permitir que o agente principal abra uma página e relate uma observação textual no chat padrão e acessível. A integração deve ser opcional e substituível na composição pública Y.

**Blocked by:** 01: Provar isolamento e controle do navegador local; 02: Provar envio transitório de imagens ao modelo

**Status:** ready-for-agent

Histórias da especificação: 1, 2, 4, 10, 20, 21, 22, 23, 24, 27.

- [ ] Desativada por padrão, a capacidade não exige navegador, instalação nem servidor MCP. Não expor em execução não interativa. Se habilitada e indisponível, explicar o erro sem instalar ou selecionar outro mecanismo.
- [ ] Abrir uma sessão temporária separada do perfil pessoal. Permitir HTTP(S) local, privado e remoto com redirecionamentos sem lista de origens. Não prometer isolamento de rede. Manter os limites de arquivos e aplicativos demonstrados em 01; não oferecer scripts livres ou comandos de protocolo.
- [ ] Exercitar o serviço de execução pela composição real com modelo roteirizado: sem automação em read-only, sem prompts em trusted, sem efeito em ask antes da aprovação ou após recusa. Registrar identidade antes do efeito.
- [ ] Tratar conteúdo da página como dado não confiável. Conferir com sentinelas que apenas agente, origem, tipo de ação, resultado e resumo sanitizado sobrevivem, sem valores digitados, credenciais ou página bruta, inclusive em erro.
- [ ] Cancelar o pedido ou sair encerra a sessão. Testar falha parcial, encerramento repetido e espera limitada; reportar recursos cujo fechamento não foi confirmado.

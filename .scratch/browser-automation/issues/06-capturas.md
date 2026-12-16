# 06: Verificar defeitos visuais com capturas

**What to build:** Comparar a área visível antes e depois da correção de um botão cortado, distinguindo evidência visual de mera presença do elemento na página.

**Blocked by:** 03: Abrir e observar uma página no chat

**Status:** ready-for-agent

Histórias da especificação: 7, 8, 20, 21, 22, 27.

- [ ] Usar uma página em que o botão existe nas duas versões. Capturar a área visível e demonstrar que o modelo recebe a imagem correspondente a cada observação autorizada.
- [ ] Em trusted enviar sem prompt; em read-only não iniciar automação. Em ask identificar agente, página, provedor e modelo antes de cada envio e solicitar aprovação para aquela imagem e destino.
- [ ] Testar recusa, troca de destinatário, perda ou substituição da captura e modelo sem suporte. Não enviar com autorização antiga nem afirmar que houve verificação visual sem análise.
- [ ] Confirmar no fluxo integrado, inclusive em falha e cancelamento, que não ficam imagens em arquivos, logs, histórico ou checkpoints do Opera. Preservar apenas o resumo sanitizado.

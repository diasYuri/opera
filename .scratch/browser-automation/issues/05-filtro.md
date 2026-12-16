# 05: Reproduzir e verificar um filtro defeituoso

**What to build:** Permitir ao agente preencher campos comuns, rolar, selecionar, clicar e aguardar mudanças com prazo. Relatar o que mudou nos resultados, não apenas quais ações executou.

**Blocked by:** 03: Abrir e observar uma página no chat

**Status:** ready-for-agent

Histórias da especificação: 3, 5, 6, 20, 21, 22, 23, 25, 27.

- [ ] Em uma aplicação local determinística, reproduzir o filtro que mantém todos os itens, repetir o fluxo corrigido e comparar os itens observados. Demonstrar timeout e cancelamento de uma espera.
- [ ] Aplicar a política antes de efeitos independentemente do rótulo do botão. Em ask, vincular aprovação ao agente, operação, alvo e precondições. Mudar o alvo durante a espera e comprovar que não ocorre clique por aproximação; observar de novo e renovar aprovação quando necessário.
- [ ] Simular perda da confirmação depois de o destino receber o clique. Registrar resultado incerto, sem alegar reversão. Retomar não envia novo clique sem reconciliação explícita conforme ADR 003.
- [ ] Verificar que valores digitados e conteúdo bruto não aparecem em registros ou checkpoints de sucesso, falha e recuperação. Não automatizar o fornecimento de credenciais.

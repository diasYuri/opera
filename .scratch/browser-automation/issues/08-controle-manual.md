# 08: Assumir e devolver o controle para login manual

**What to build:** Permitir que o usuário faça login diretamente na janela local visível da sessão principal, sem entregar credenciais ao agente. Devolver o controle somente por ação explícita.

**Blocked by:** 04: Supervisionar páginas e sessões com /browser; 05: Reproduzir e verificar um filtro defeituoso; 06: Verificar defeitos visuais com capturas

**Status:** ready-for-agent

Histórias da especificação: 17, 18, 19, 20, 21, 24, 27.

- [ ] Invalidar ações e aprovações pendentes. Confirmar suspensão de ações, leituras e capturas antes de sinalizar que o usuário pode digitar. Sem janela ou sem suspensão segura, informar indisponibilidade.
- [ ] Em navegador real, testar senha e segundo fator fictícios inseridos fora do chat. Comprovar ausência de observação, captura e atuação do agente durante o controle manual e bloqueio de uploads e downloads.
- [ ] Antes da devolução, avisar sobre acesso aos dados visíveis e envio de imagens sem prompt em trusted. Após devolução, observar novamente antes de agir; cliques e autorizações anteriores não voltam a valer.
- [ ] Confirmar que cancelar ou fechar funciona durante a intervenção e que valores sensíveis não aparecem nos registros. Verificar indisponibilidade para qualquer sessão que não seja a principal.

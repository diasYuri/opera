# 01: Provar isolamento e controle do navegador local

**What to build:** Avaliar Playwright local como primeiro candidato, sem adotá-lo ainda. Demonstrar em navegador real que o usuário consegue controlar a navegação de um agente sem expor seu perfil nem interferir na sessão de outro.

**Blocked by:** None (can start immediately)

**Status:** ready-for-agent

Histórias da especificação: 10, 15, 17, 24.

- [ ] Em aplicação local controlada, abrir dois ambientes temporários, comprovar separação de páginas e cookies e fechar um sem afetar o outro. Não usar o perfil pessoal.
- [ ] Demonstrar em janela visível que, durante o controle manual, o agente não consegue agir, observar nem capturar a página. Confirmar que a captura da área visível fora desse período não exige arquivo de imagem.
- [ ] Exercitar redirecionamentos HTTP(S) e impedir acesso direto a arquivos, páginas internas e abertura de aplicativos. Testar bloqueio de uploads e downloads inclusive durante o controle manual.
- [ ] Cancelar durante uma espera, simular inicialização parcial e repetir o fechamento. Verificar liberação dos recursos adquiridos e relatar falhas ou prazos excedidos sem confirmar fechamento indevido.
- [ ] Registrar ambiente, passos reproduzíveis e evidências sanitizadas por requisito. Um limite não comprovado, inclusive por falta de ambiente gráfico, mantém a adoção bloqueada; não substituir prova real por simulação.

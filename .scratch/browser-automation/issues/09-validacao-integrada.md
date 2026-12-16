# 09: Validar o fluxo combinado com navegador real

**What to build:** Verificar a jornada completa em aplicação local controlada com navegador real e destino de modelo simulado. Exercitar as interações entre login, delegação, comparação e encerramento, sem depender de contas ou serviços externos.

**Blocked by:** 07: Delegar testes a subagentes isolados; 08: Assumir e devolver o controle para login manual

**Status:** ready-for-agent

Histórias da especificação: 3, 7, 8, 12, 15, 16, 17, 18, 19, 24, 25, 26, 27.

- [ ] Após login manual do principal, delegar duas investigações. Confirmar que os filhos não recebem autenticação, controle manual ou aprovações do principal e que encerrar um não interrompe os demais.
- [ ] Reproduzir o filtro defeituoso e o botão cortado, repetir após a correção e comparar evidências. Conferir o comportamento após login em trusted e ask, inclusive recusa de imagem. Confirmar indisponibilidade em read-only.
- [ ] Exercitar supervisão em ambos os modos do chat, cancelar com trabalho pendente e retomar após perda de confirmação de clique. Verificar no destino que não houve repetição, nem reaparecimento de páginas ou login.
- [ ] Inspecionar registros, histórico, checkpoints e arquivos temporários com sentinelas. Confirmar encerramento dos recursos e ausência de dados excluídos.
- [ ] Registrar passos reproduzíveis, ambiente, resultados e verificações gráficas não executadas. Não declarar a jornada validada sem evidência real de isolamento, suspensão e fechamento.

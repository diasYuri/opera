# 02: Provar envio transitório de imagens ao modelo

**What to build:** Determinar se o Opera consegue enviar uma imagem ao modelo pelo SDK Y público fixado, sem guardar a imagem para retomar a conversa. Usar imagem sintética em memória e destino simulado, sem navegador ou serviço pago.

**Blocked by:** None (can start immediately)

**Status:** ready-for-agent

Histórias da especificação: 7, 8, 21, 27.

- [ ] Pela composição real do Opera, provar que o destino recebe a imagem esperada quando autorizado e nada recebe em caso de recusa ou modelo incompatível.
- [ ] Inspecionar histórico, logs, checkpoints e arquivos temporários em sucesso, erro, cancelamento e retomada, procurando os bytes e representações codificadas da imagem sentinela.
- [ ] Demonstrar que retomar sem a imagem original não reenvia nem substitui a captura. Distinguir a retenção do Opera da retenção do provedor.
- [ ] Registrar como reproduzir a prova e quais contratos públicos foram verificados. Se a versão publicada não atender, documentar o bloqueio para adoção, sem depender de APIs privadas ou persistência temporária.

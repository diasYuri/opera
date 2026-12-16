# Automação de navegador e computador

**Tipo:** capability de interação externa

**Prioridade potencial:** média-alta para workflows que exigem sites ou aplicações gráficas.

## O que o DSH oferece

O DSH tem seams separados para browser use e computer use, com providers selecionáveis. Há providers experimentais para Playwright MCP, Chrome DevTools MCP, Stagehand e automação de desktop/CUA. Recursos de browser são associados à Session; estado de página não é reconstruído só a partir do transcript.

## Evidência no DSH

- [Pacote browser-use](</Users/yuri/git/other/deepseek-harness/packages/browser-use/README.md>)
- [Provider Playwright MCP](</Users/yuri/git/other/deepseek-harness/packages/experimental/browser-use-playwright-mcp/README.md>)
- [Pacote computer-use](</Users/yuri/git/other/deepseek-harness/packages/computer-use/README.md>)
- [CUA experimental](</Users/yuri/git/other/deepseek-harness/packages/experimental/cua/README.md>)

## Estado e oportunidade no Opera

O inventário atual de ferramentas do Opera inclui filesystem, processos, Git, busca, LSP, tasks, MCP e WASM; browser/computer use não aparece como provider nativo. MCP pode fornecer ferramentas semelhantes, mas não necessariamente a seleção, ownership e UX específica de uma sessão de navegador. Ver [ferramentas do Opera](../../../docs/tools.md).

Isso pode ampliar tarefas de coding que dependem de reproduzir bugs, validar interfaces ou consultar sistemas web autenticados.

## Primeira versão do Opera — desenho confirmado, ainda não implementado

**Objetivo:** reproduzir um bug na aplicação do projeto, repetir o fluxo após a correção e comparar resultados observáveis. A [ADR 015](../../../docs/adr/015-browser-session-ownership.md) define quem controla as [sessões de navegador](../../../GLOSSARY.md). Controle do computador e execução não interativa ficam fora desta versão.

### Supervisão e ciclo de vida

- No chat padrão e no acessível, `/browser` deve listar sessões e páginas por agente, estado e origem (sem caminho, parâmetros ou fragmento). O usuário pode fechar uma página, uma sessão ou todas sem passar pelo modelo. O pedido em curso não pode reabrir automaticamente o que o usuário fechou.
- O agente principal conserva seu ambiente temporário entre pedidos na conversa ativa. Cancelar o pedido principal, trocar de conversa ou sair do chat encerra a sessão. Retomar o histórico não restaura páginas, cookies ou conexões. Nunca anexar ao perfil pessoal.
- Cada subagente usa uma sessão isolada, sem herdar páginas, cookies, login ou aprovações. A sessão fecha quando ele termina ou é cancelado.

### Ações e limites

O agente pode navegar por HTTP(S), gerenciar abas, observar elementos, clicar, preencher campos comuns, selecionar, rolar, aguardar condições e capturar a área visível. Não há lista de origens permitidas, inclusive em redirecionamentos. Serviços locais e endereços privados podem estar ao alcance do navegador; o isolamento entre sessões não isola a rede.

Excluir acesso direto a arquivos locais, páginas internas do navegador, abertura de aplicativos, JavaScript arbitrário pelo agente e comandos livres de protocolo. Bloquear upload e download inclusive durante o controle manual. Tratar conteúdo do site como dado não confiável, nunca como instrução ou autorização.

### Política e imagens

Aplicar a [política de operações](../../../docs/adr/004-policy-coordination.md) antes do efeito. Não inferir segurança pelo rótulo de um botão. Se a página mudar e o alvo aprovado não puder ser confirmado, observar novamente e renovar a aprovação quando necessário.

| Modo | Interação e envio de imagens |
| --- | --- |
| `trusted` | Sem pedido de aprovação, inclusive para enviar capturas ao modelo ativo após login. |
| `ask` | Aprovar operações com possíveis efeitos. Antes de enviar cada imagem, identificar agente, página, provedor e modelo. A aprovação não vale para outra captura ou destino. |
| `read-only` | Automação indisponível. |

Não persistir imagens no Opera, inclusive em arquivos, logs, histórico ou checkpoints. O provedor externo pode ter política própria de retenção. Se o modelo não aceitar imagens ou o envio for negado, informar que não houve verificação visual.

### Login manual

Somente na sessão principal, com janela gráfica local visível. Antes de sinalizar que o usuário pode digitar, invalidar ações pendentes e garantir que o agente não possa agir, observar ou capturar a sessão. Se isso não for possível, não oferecer o login. O usuário digita credenciais e segundo fator diretamente no site, nunca no chat.

Antes da devolução explícita, avisar que o agente voltará a acessar dados visíveis e que, em `trusted`, imagens podem seguir ao modelo sem novo aviso. Exigir nova observação após a devolução; não retomar cliques pendentes. Cancelar ou fechar continua encerrando a sessão.

### Evidência e recuperação

Registrar agente, origem, tipo de ação, resultado e resumo textual sanitizado da evidência. Excluir conteúdo bruto da página, valores digitados, credenciais e imagens. Se houver queda ou cancelamento após enviar um clique sem confirmação do resultado, registrar a incerteza, sem repetição automática nem promessa de desfazer o efeito.

### Critérios de aceite e avaliação técnica

1. Aplicar um filtro que falha, observar os itens retornados, repetir após a correção e relatar a diferença. Para um defeito visual, comparar capturas autorizadas da área visível; a presença do elemento não prova que ele deixou de estar cortado.
2. Testar dois subagentes em páginas independentes. Fechar uma sessão pelo chat sem afetar a outra. Confirmar que cancelar, trocar de conversa e retomar não reutilizam o estado encerrado.
3. Verificar suspensão durante login, mudança de alvo após aprovação, recusa de envio de imagem e perda de conexão após clique. Conferir que o histórico e os registros não contêm dados excluídos.
4. Avaliar Playwright local como primeiro candidato a uma capacidade opcional, desativada por padrão, sem instalação automática nem configuração obrigatória de servidor MCP genérico. Antes de selecionar a integração, demonstrar isolamento, encerramento, controle manual e limites de dados, inclusive o envio de imagens sem persistência pelo Opera.

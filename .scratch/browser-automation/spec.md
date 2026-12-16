# Automação de navegador para reproduzir e verificar bugs

Status: ready-for-agent

## Problem Statement

Quem pede ao Opera que corrija um bug de interface precisa saber se ele foi reproduzido e se o comportamento mudou após a correção. Ler o código ou localizar um botão não demonstra que o filtro funciona ou que o botão está inteiramente visível. Hoje, ferramentas externas podem oferecer navegação, mas o usuário não tem um controle uniforme no chat para saber qual agente está em qual página, entrar em um site sem entregar a senha ao agente ou encerrar a navegação independentemente do modelo.

## Solution

Oferecer automação de navegador opcional no chat padrão e acessível. O agente observa o problema em uma página, repete o fluxo após a alteração e relata o resultado antes e depois, distinguindo o que verificou do que não conseguiu observar. O usuário supervisiona páginas e sessões com `/browser`, pode assumir o controle para fazer login e pode interromper a automação. Cada agente trabalha em um ambiente temporário próprio, separado do navegador pessoal.

## User Stories

1. Como desenvolvedor, quero usar o Opera sem habilitar a automação, para que o chat não dependa de um navegador instalado.
2. Como desenvolvedor, quero habilitar a capacidade explicitamente e entender falhas de inicialização, para que eu possa corrigir a configuração sem instalações inesperadas.
3. Como desenvolvedor, quero reproduzir um filtro defeituoso e comparar os itens retornados após a correção, para que eu saiba se o problema foi resolvido.
4. Como desenvolvedor, quero testar aplicações locais e remotas com redirecionamentos, para que eu possa validar o mesmo fluxo em ambientes diferentes.
5. Como desenvolvedor, quero que o agente preencha campos comuns, selecione opções e aguarde mudanças observáveis, para que consiga verificar interfaces assíncronas.
6. Como desenvolvedor, quero que o agente encontre novamente um alvo alterado, para que não clique em outro controle por engano.
7. Como desenvolvedor, quero comparar capturas da área visível antes e depois, para que possa verificar defeitos de apresentação.
8. Como desenvolvedor, quero saber quando a análise visual não ocorreu, para que eu não confunda presença de um elemento com apresentação correta.
9. Como usuário do chat, quero continuar da página aberta no pedido anterior, para que eu possa investigar outra hipótese sem refazer todo o fluxo.
10. Como usuário, quero separar a navegação automatizada do meu perfil pessoal, para que o agente não receba minhas abas ou cookies existentes.
11. Como usuário, quero listar páginas, origens, estados e agentes pelo chat, para que eu saiba o que está ativo.
12. Como usuário do modo acessível, quero os mesmos controles por texto, para que eu não dependa da interface de tela cheia.
13. Como usuário, quero fechar uma página, uma sessão ou todas sem consultar o modelo, para que eu consiga interromper o trabalho mesmo durante um pedido.
14. Como usuário, quero que o pedido atual respeite o fechamento manual, para que ele não reabra automaticamente o que encerrei.
15. Como responsável pela delegação, quero sessões independentes para subagentes, para que dois testes não disputem a mesma página nem compartilhem autenticação.
16. Como responsável pela delegação, quero que o fim de um subagente feche somente sua sessão, para que as demais investigações continuem.
17. Como usuário, quero assumir a janela do agente principal sem observação ou interação automatizada, para que eu possa digitar senha e segundo fator diretamente no site.
18. Como usuário, quero saber o que poderá ser enviado ao modelo antes de devolver o controle, para que eu possa decidir se deixo a página autenticada aberta.
19. Como usuário, quero que o agente observe novamente a página após o login, para que não execute ações planejadas antes da minha intervenção.
20. Como usuário de `trusted`, quero que ações e envios de imagens ocorram sem pedidos de aprovação, para que o fluxo siga a política escolhida.
21. Como usuário de `ask`, quero revisar ações com possíveis efeitos e cada imagem por destino, para que eu possa recusar um envio específico.
22. Como usuário de `read-only`, quero a automação indisponível, para que a navegação não produza efeitos externos nesse modo.
23. Como usuário, quero que conteúdo de páginas não conceda permissões, para que um site não possa ampliar o que autorizei.
24. Como usuário, quero cancelar um pedido e encerrar a navegação correspondente, para que páginas não permaneçam ativas sob responsabilidade do agente cancelado.
25. Como usuário, quero saber se um clique teve resultado incerto, para que eu possa verificar o efeito antes de autorizar outra tentativa.
26. Como usuário, quero trocar de conversa ou sair sem preservar a sessão de navegador, para que a retomada do histórico não recupere acesso autenticado.
27. Como usuário, quero consultar um resumo sanitizado das observações, para que eu possa revisar a investigação sem persistir imagens, segredos ou conteúdo bruto.

## Implementation Decisions

### Composição e disponibilidade

- Seguir as ADRs 001, 003, 004, 009 e 015. O core compõe uma capacidade opcional sobre o runtime público Y. A configuração começa desativada; não iniciar navegador, instalar software ou exigir servidor MCP genérico no caminho padrão. Se a integração selecionada não estiver disponível, informar o motivo sem trocar silenciosamente de mecanismo.
- O módulo de execução coordena identidade, autorização, cancelamento e vínculos entre conversa, execução e agente. O componente de automação controla os recursos vivos; o adapter externo implementa as operações do navegador. A interface de chat apresenta estado e encaminha intenções, sem manipular diretamente conexões ou processos.
- Avaliar Playwright local primeiro, não como escolha definitiva. Antes de adotar a integração, provar os limites de isolamento, encerramento, controle manual, transferências de arquivos e tratamento transitório de imagens. Se um requisito não puder ser garantido, documentar o bloqueio em vez de reduzir o contrato. MCP é um transporte possível, não o proprietário da sessão.

### Sessões e supervisão

- A sessão de navegador é temporária e exclusiva de um agente. A principal continua entre pedidos concluídos na conversa ativa. Cancelar o pedido principal, trocar de conversa ou sair encerra a sessão e cancela o trabalho dependente. Concluir ou cancelar um subagente encerra a sessão dele. Não herdar aprovações, cookies, páginas ou login. O isolamento não impede efeitos sobre os mesmos dados no servidor.
- No chat interativo e acessível, `/browser` lista sessões e páginas por agente, estado e origem, sem credenciais, caminho, parâmetros ou fragmento. Permitir fechar página, sessão ou todas por identidade inequívoca, inclusive durante a execução, sem pedir ao modelo. Impedir reabertura automática pelo mesmo pedido e descartar resultados tardios de recursos encerrados.
- Liberar aquisições parciais e encerrar recursos de forma idempotente, com espera limitada e falhas visíveis. Não declarar fechamento confirmado se a integração não o confirmou. A retomada de histórico não recria páginas ou conexões nem reutiliza perfis.

### Navegação e controle manual

- Permitir HTTP e HTTPS sem filtro de origem, inclusive redirecionamentos, serviços locais e endereços privados. Não apresentar isso como isolamento de rede. Limitar as ações do agente a navegar, gerenciar abas, observar elementos, clicar, preencher campos comuns, selecionar, rolar, aguardar condições com limite e capturar a área visível.
- Excluir acesso direto a arquivos, páginas internas, aplicativos externos, comandos livres de protocolo e JavaScript arbitrário pelo agente. Bloquear uploads e downloads inclusive durante o controle manual. Conteúdo de páginas é dado não confiável, não instrução ou permissão.
- Reservar o controle manual à sessão principal, em janela gráfica local visível. Invalidar ações e aprovações pendentes da sessão, suspender ações, leituras e capturas e só então sinalizar que é seguro interagir. Sem janela ou suspensão segura, informar indisponibilidade. Credenciais e segundo fator são inseridos pelo usuário no site, nunca pelo agente nem no chat.
- Antes da devolução, informar que dados visíveis voltarão a ficar acessíveis ao agente e que, em `trusted`, imagens podem seguir ao modelo sem novo aviso. Aguardar devolução explícita e exigir nova observação antes de agir. Não retomar cliques antigos. Cancelamento e fechamento permanecem disponíveis.

### Política, evidência e recuperação

- Aplicar a política efetiva do Opera antes do efeito. Não classificar segurança pelo texto do botão. Vincular autorização ao agente, operação, alvo e precondições. Revalidar antes de agir; diante de alvo incerto, observar novamente e renovar a aprovação quando a operação mudar.
- `trusted`: sem prompts de aprovação para ações ou envio de imagens ao modelo ativo, mesmo após login. `ask`: aprovar operações com efeitos possíveis e, antes de cada envio de imagem, identificar agente, página, provedor e modelo. A autorização não vale para outra imagem ou destinatário. `read-only`: automação indisponível.
- Imagens são transitórias. Não gravá-las em arquivos, histórico, logs ou checkpoints do Opera. Se uma imagem desaparecer antes do envio, não substituí-la sob a autorização anterior. Distinguir retenção do Opera da política do provedor externo. Se o envio for recusado ou o modelo não aceitar imagens, informar que não houve verificação visual.
- Registrar agente, origem, tipo de ação, resultado e resumo textual sanitizado. Excluir valores digitados, credenciais, conteúdo bruto e imagens, inclusive nos caminhos de erro e recuperação. Não converter uma observação de estrutura em conclusão visual.
- Preservar a identidade da operação antes de efeitos. Cancelamento não desfaz ações enviadas. Se faltar confirmação após um clique, indicar resultado incerto e impedir repetição automática até reconciliação explícita conforme a ADR 003.

## Testing Decisions

- Concentrar os testes de comportamento no serviço de execução aberto pela composição real do core, com modelo roteirizado e integração de navegador substituível. Verificar o que o usuário observa, os efeitos recebidos pelos destinos e os dados persistidos, não a ordem de chamadas internas. Seguir os precedentes de busca web após aprovação, recuperação de aprovação de subagentes e cancelamento antes do fechamento dos stores.
- Exercitar uma aplicação local determinística: antes da correção, aplicar o filtro mantém a lista original; depois, repetir os passos retorna apenas os itens esperados. Exigir relato comparativo. Em um caso separado, manter o botão presente, mas cortado, para distinguir observação estrutural de análise visual. Verificar recusa e modelo sem suporte.
- Cobrir a matriz de políticas com destinos simulados. Em `ask`, comprovar ausência de efeito antes da autorização e após recusa, mudança de alvo, imagem ou destino. Em `trusted`, comprovar ausência de prompt inclusive após login. Em `read-only` e com capacidade desativada, confirmar ausência de atividade de navegador.
- Testar dois subagentes e o principal com estados distintos, continuidade entre pedidos, fechamento seletivo e total, cancelamento durante espera, falha parcial, troca de conversa, respostas tardias e retomada. Simular queda depois do envio de um clique e verificar que o destino não recebe uma segunda ação.
- Usar valores sentinela para procurar dados excluídos em registros, histórico, checkpoints e arquivos temporários. Testar também falhas, controle manual e instruções maliciosas na página. Seguir o precedente dos testes de integração MCP que verificam ausência de vazamento e limpeza de recursos.
- Complementar o serviço apenas onde necessário: testar `/browser` pela entrada dos dois modos do chat, seguindo os testes de atividade acessível, e validar o adapter com navegador real em ambiente local controlado. Demonstrar que o agente não lê, captura nem age durante o login, que a devolução exige nova observação e que redirecionamentos, arquivos e encerramento respeitam os limites. Registrar verificações gráficas não executadas; uma simulação não comprova esses limites.

## Out of Scope

Controle do computador, execução não interativa, conexão ao navegador pessoal, perfis persistentes, login automatizado ou manual por subagentes, transferência de arquivos, armazenamento de capturas, scripts livres do agente, filtro de origens e instalação automática. Não prometer isolamento de rede, reversão de efeitos, ausência de retenção pelo provedor externo ou suporte universal a modelos visuais.

## Further Notes

A ADR 015 fixa a responsabilidade pelas sessões, não a tecnologia. A primeira validação técnica deve demonstrar que a integração local e o caminho público de envio ao modelo conseguem cumprir o contrato sem persistir imagens. A especificação está pronta para implementação; isso não significa que a capacidade já esteja disponível.

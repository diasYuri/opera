# 01 · Definir fontes e identidade do histórico

Status: done

Dependências — —

[Contrato e critérios comuns](../spec.md)

## Trabalho

Mapear em internal/core/component_runner.go, execution e SDK Y v1.4.0 a origem de mensagens, recall, recursos, steering e avisos. Especificar a revisão do ADR 013 e o contrato de cobertura. Registrar um exemplo da requisição emitida por cada caminho, incluindo mensagens multimodais, geração antiga e histórico resumido.

## Aceite

Distinguir pedido humano de dado sintético com evidência de origem. Demonstrar como localizar fonte estável antes de omitir qualquer trecho. Documentar lacunas do Y e condicionar só a integração afetada à publicação necessária.

## Comments

- Contrato de especificação concluído em [contract-01.md](../contract-01.md).
- Mapeadas todas as fontes de requisição em Opera e SDK Y v1.4.0 (`pkg/agent/request.go`, `hooks.go`, `runtime_hooks.go`, `retry.go`, `pkg/providers/*`, `pkg/storage/sqlite/execution.go`), com 5 exemplos concretos de payload (chat/headless, subagent/child, multimodal, geração legada e histórico já resumido).
- Definidos o contrato de proveniência (`MessageOrigin`, envelope `Details` interno sem vazamento wire, identidade de mensagem/grupo com `MessageIdentity` + `SourceRef` imutável antes de qualquer omissão) e a revisão de fronteiras do ADR 013.
- Documentadas as lacunas concretas do SDK Y v1.4.0 (contagem sem flag de precisão, classificação de overflow apenas em HTTP 413 e bloqueio de retry automático com `MaxRetries(0)` + ausência de sinal pré-stream), condicionando apenas a retentativa automática pós-rejeição a uma evolução futura do Y sem bloquear as Etapas 02–08.
- Fronteiras de pacotes, ownership de arquivos e interfaces Go congelados para execução paralela das Etapas 02 e 03 sem conflitos de tipo.

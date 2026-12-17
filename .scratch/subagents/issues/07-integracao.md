# 07 — Integrar revisão, colaboração e recuperação

Status: needs-triage
Blocked by: 04, 05, 06

## Escopo

Executar o cenário A/B/C da especificação com mensagem de B, queda de A e alteração de tentativa. Projetar estado, motivo, evidência e próxima ação em CLI, /agents, inspeção e eventos. Revisar redaction, retenção, perfis e branch.

Ver [especificação](../spec.md) para contratos e limites.

## Aceite

C inicia uma vez após revisão válida. B não repete trabalho. Mensagem não conclui task. UI descarta respostas obsoletas e respeita acessibilidade. JSONL legado continua legível e inspect não cria provider.

## Comments

Implementação e verificação registradas no [relatório integrado](../validation-final.md).

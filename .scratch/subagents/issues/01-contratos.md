# 01 — Congelar o comportamento atual

Status: ready-for-agent
Blocked by: none

## Escopo

Capturar fixtures sanitizadas de filhos queued, running, waiting_approval, completed, failed e canceled, além de interrupted projetado. Registrar JSON de tools, sessões e checkpoints, geração e digest de perfil. Incluir worker offline com dois irmãos e um neto.

Ver [especificação](../spec.md) para contratos e limites.

## Aceite

O binário atual lê os casos e os testes comprovam paternidade, task implícita, espera por ID ou todos, códigos 3/4/130 e inspeção sem execução. Medir a linha de base de tempo e tokens.

## Comments

Implementação e verificação registradas no [relatório integrado](../validation-final.md).

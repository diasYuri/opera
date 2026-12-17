# 02 — Remover a dependência da extensão de subagentes

Status: needs-triage
Blocked by: 01

## Escopo

Alterar Child e seu codec em work.go, work_tools.go e children_resume.go. Separar registro das quatro tools do registro task_* dentro do mesmo pack. Restringir o modelo de produto aos campos usados e preservar os demais no codec legado.

Ver [especificação](../spec.md) para contratos e limites.

## Aceite

Fixtures de 01 sobrevivem a leitura, retomada e regravação. Nenhum import Go de pkg/extensions/subagents. Nenhum segundo runner, alteração de versão Y ou mudança incidental de schema de tool.

## Comments

Implementação e verificação registradas no [relatório integrado](../validation-final.md).

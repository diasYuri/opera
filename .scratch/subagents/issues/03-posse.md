# 03 — Garantir uma tentativa vigente por atribuição

Status: needs-triage
Blocked by: 02

## Escopo

Implementar intenção idempotente, vínculo pai/nó/run, versão, posse entre processos e finalização única. Integrar CAS do SQLite e transações necessárias. Cobrir spawn manual e retomada direta. Proteger efeitos contra tentativa vencida.

Ver [especificação](../spec.md) para contratos e limites.

## Aceite

Dois processos disputando o mesmo trabalho produzem um executor. Falha após cada escrita de admissão converge sem duplicação. Cancelamento durável vence retorno tardio. Erro com exit code zero não conclui filho.

## Comments

Implementação e verificação registradas no [relatório integrado](../validation-final.md).

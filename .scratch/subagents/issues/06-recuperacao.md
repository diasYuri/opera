# 06 — Recuperar trabalho interrompido com segurança

Status: needs-triage
Blocked by: 03

## Escopo

Implementar supervisor, prazos, classificação e reconciliação da seção 3. Exercitar queda de processo, cancelamento e drain. Preservar contagem de tentativas e decisão de aprovação específica.

Ver [especificação](../spec.md) para contratos e limites.

## Aceite

Matar processo antes do primeiro checkpoint, após efeito e após conclusão. Resume recupera só o necessário, bloqueia in_doubt e respeita cancelamento. Simular filho paralisado e falha transitória com raiz viva. Testar esgotamento, negativa e tentativa obsoleta.

## Comments

Implementação e verificação registradas no [relatório integrado](../validation-final.md).

# 05 — Permitir colaboração entre membros da árvore

Status: needs-triage
Blocked by: 03

## Escopo

Implementar ferramentas, autorização no host, histórico, recibos e cursor conforme seção 2. Integrar o aviso de novidades ao próximo ponto seguro. Separar leitura, publicação e spawn.

Ver [especificação](../spec.md) para contratos e limites.

## Aceite

Irmão recebe decisão antes do término do autor. Leitor offline recupera mensagens após reinício. Testar concorrência, repetição, lacunas, quotas, autor falso, canal privado, branch, leitor sem escrita e ausência de wakeup ou autorização por texto.

## Comments

Implementação e verificação registradas no [relatório integrado](../validation-final.md).

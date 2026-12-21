# 04: Delegar critérios e revisar a tentativa vigente

**What to build:** A raiz distribui uma fatia a um subagente autorizado, recebe uma entrega estruturada e só libera os dependentes após verificar a evidência da tentativa vigente. A raiz continua responsável pela integração.

**Blocked by:** 01 · Exigir evidência para concluir uma correção local

**Status:** done

Spec: [Trabalho profundo para agentes do Opera](../spec.md)

- [x] O brief contém escopo, critérios, dependências aceitas e evidência que o subagente está autorizado a consultar.
- [x] Um filho pode terminar o run e deixar lacunas explícitas. Uma entrega obrigatória parcial ou declarada pronta com evidência inexistente, obsoleta ou de outra tentativa não libera dependentes.
- [x] Uma entrega completa com evidência vinculada pode ser aceita explicitamente. Se a integração falhar depois do aceite das partes, a raiz não anuncia conclusão verificada.
- [x] Inspeção distingue estado do run, estado da entrega, tentativa e próxima ação. Planos e checkpoints legados preservam seus contratos.

## Validação

`TestDelegatedCorrectionRequiresCurrentEvidenceAndIntegratedCheck` exercita critério no brief, recusa de referência inventada, aceite da tentativa vigente e falha de integração após o aceite do filho. Os testes de composição preservam os digests legados.

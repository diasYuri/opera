# 09: Investigar offline as recusas sobre eleições

**What to build:** Uma reprodução offline permite identificar como o brief chega ao provider de assinatura e como o runtime classifica a resposta do provider.

**Blocked by:** None (can start immediately)

**Status:** ready-for-agent

Spec: [Supervisão e recuperação de subagentes](../spec.md)

- [ ] Capturar com fixtures sanitizadas o request final incluindo papéis, ordem, brief, skills relevantes, contexto e resultados de ferramentas.
- [ ] Distinguir resposta textual de evento estruturado de recusa quando exposto pelo provider. Registrar o limite da evidência sobre a origem das recusas.
- [ ] Manter reproduções e relatório local verificáveis, sem credenciais ou chamadas externas. Se houver defeito reproduzível no adapter, corrigi-lo com teste de regressão dentro da fronteira observada.

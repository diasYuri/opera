# Fixture agregado de delegação legada

Fixture agregado sanitizado criado a partir do contrato em `HEAD`
(`7e3446886cd3cc7c3a320748c075efd843d1319c`). Ele reúne metadata de sessão,
checkpoint Y, gerações de tools/skills, modo e perfil, entrada do catálogo da
sessão e o registro achatado do filho Y com `result` legado e `outcome` Opera.
O único valor substituído na carga é o caminho de workspace, marcado como
`$WORKSPACE`; não há credenciais ou conteúdo de usuário.

O teste de inspeção lê sessão, checkpoint e filho. Também fixa os digests de
tools, modo e perfil e verifica que `result` legado continua opaco e campos
legados desconhecidos continuam preservados. A retomada com provider roteirizado
offline passa mantendo a opção de delegação padrão.

## Integração concluída

O teste inicial demonstrou uma divergência de geração após habilitar as novas
tools. A correção reconhece o digest anterior removendo apenas os descritores
novos da comparação. O runtime mantém a identidade da geração persistida. O
Guard impede chamadas fora da geração. Alterações nas demais tools ou nas
extensões continuam invalidando a comparação.

Os testes de TestLegacyDelegationFixture passaram após a integração,
incluindo a retomada offline de checkpoints antigos com a nova composição padrão. A
inspeção pública oculta campos opacos, enquanto uma segunda leitura pelo
módulo confirma que o registro durável conservou esses dados.

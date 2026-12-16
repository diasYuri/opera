# Opera

O Opera coordena agentes de código e as ações que o usuário os autoriza a realizar.

## Linguagem

**Automação de navegador**:
Interação do agente com páginas web, sem controle sobre outros aplicativos ou a área de trabalho.
_Evitar_: browser use, controle do computador

**Sessão de navegador**:
Ambiente temporário de **Automação de navegador** exclusivo de um agente, com páginas e dados de navegação próprios. A sessão do agente principal pode atravessar vários pedidos na conversa ativa, mas não faz parte do histórico.
_Evitar_: sessão do Opera, perfil pessoal

**Controle manual**:
Período em que só o usuário interage com a **Sessão de navegador** do agente principal, por exemplo para entrar em um site. O agente não observa nem controla essa sessão até o usuário devolvê-la.
_Evitar_: controle do computador

**Controle do computador**:
Interação do agente com a área de trabalho e as janelas de aplicativos. É uma capacidade distinta da **Automação de navegador**.
_Evitar_: computer use, CUA

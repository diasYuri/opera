# ADR 018 — Trabalho profundo sob demanda

Status: aceita.

A seleção automática por palavras confundiu um pedido de desenho completo da
arquitetura com uma auditoria integral. A execução analisada consumiu 37 minutos
e 982 leituras paginadas. Cobertura de bytes mede o material disponibilizado,
enquanto uma conclusão técnica precisa de evidência relevante para a pergunta.

Novas sessões carregam a skill embarcada `deep-work` a pedido do usuário
(`$deep-work`) ou por decisão do agente (`skill_load`). O agente verifica primeiro
as fontes mais prováveis e amplia a investigação quando a evidência ou o impacto
justifica. Usa os mecanismos existentes de tarefas e delegação quando úteis e
distingue conclusões verificadas, hipóteses e lacunas relevantes.

Novas sessões não recebem contratos automáticos por palavras do pedido. A skill
oferece orientação dentro das permissões já atribuídas à execução. Checkpoints
existentes mantêm os contratos originais, suas ferramentas e regras de aceite.

Os procedimentos de tarefas e supervisão ficam em referências da skill
independente `work-coordination`. O prompt principal incentiva a divisão em
atribuições independentes quando a delegação está autorizada e aponta
diretamente para essa skill. O prompt informa como recuperar
um plano ativo e mantém as obrigações de aceite e reconciliação de efeitos
ao supervisionar atribuições.

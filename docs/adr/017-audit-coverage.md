# ADR 017 — Cobertura e aceite de auditorias

Status: substituída para novas sessões pela [ADR 018](018-deep-work-on-demand.md).
Checkpoints existentes preservam o contrato desta decisão.

## Contexto

Uma revisão solicitada para todo o repositório terminou depois de o agente
principal aceitar quatro entregas amostrais, incluindo uma entrega parcial.
A execução e as entregas registraram seus estados corretamente segundo o
contrato vigente. O plano não exigia evidência de cobertura do escopo pedido.

## Decisão

- A intenção de realizar uma atividade grande ativa o modo profundo. Uma
  auditoria ampla exige inventário, atribuições delimitadas, verificação e
  síntese. Em trabalhos de implementação, o plano exige critérios verificáveis
  para os componentes e contratos afetados e para a integração final.
- Em repositórios Git, a auditoria inventaria arquivos de texto rastreados e
  arquivos novos não ignorados na árvore de trabalho atual. Binários, links
  simbólicos e caminhos fora do workspace ficam fora do inventário.
- Novos planos só liberam dependentes quando suas atribuições obrigatórias
  produzem uma entrega apta para aceite. Uma entrega parcial exige resolver o
  trabalho restante. Planos persistidos preservam o contrato de sua criação.
- Um verificador independente confere achados de alta gravidade antes do
  fechamento da auditoria. Ele usa a configuração de agentes vigente.
- Quando um arquivo muda durante a auditoria, somente sua cobertura precisa ser
  revalidada.
- Quando bloqueios ou orçamento impedem completar o trabalho, a sessão preserva
  resultados úteis e lacunas explícitas e permite continuar da mesma sessão.

## Consequências

O inventário e as evidências permitem ao Opera indicar o escopo restante e
devolver lacunas concretas ao agente. A cobertura observada mede o conteúdo
disponibilizado para revisão. A verificação dos achados avalia a relação
entre a evidência e a conclusão. O ciclo de execução continua sob o SDK Y.

Políticas de escolha de modelo e nível de thinking pertencem à configuração
dos agentes e ficam fora desta decisão.

## Critérios de implementação

- O runtime registra a modalidade e os critérios de aceite no início do trabalho
  substancial. O aceite de uma implementação verifica os checks acordados.
- A união das partições cobre o inventário de auditoria. O gate verifica a
  cobertura usando leituras bem-sucedidas e o conteúdo efetivamente entregue,
  vinculado à versão do arquivo. Listagem, busca e faixas declaradas pelo
  modelo não contam como leitura integral.
- Um retry preserva o histórico e associa a nova evidência à tentativa vigente.
  Mudanças na árvore reabrem as lacunas correspondentes e preservam cobertura
  de arquivos cujo conteúdo permanece igual.
- O verificador recebe os achados e referências das partições. A síntese
  distingue verificações, hipóteses e lacunas. O fechamento exige a conclusão
  das atribuições obrigatórias e a revisão de verificação.
- A retomada carrega critérios, inventário, evidências e lacunas da mesma sessão.
  Planos e checkpoints antigos continuam usando seus contratos originais.

## Validação

Os cenários de aceitação do trabalho profundo exercitam a composição real com
providers roteirizados. A regressão da auditoria recusa quatro entregas
amostrais, retoma a mesma sessão e exige nova cobertura e revisão quando a
árvore muda. O verificador classifica o achado grave que reproduz uma limitação
aceita em ADR.

A seleção automática do contrato usa sinais do pedido, e a equivalência de
checks usa propriedades que o runtime consegue comparar. A revisão técnica
continua responsável por avaliar se essa evidência sustenta a conclusão
pedida pelo usuário.

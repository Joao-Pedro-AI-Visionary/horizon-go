# FIX-REPORT: pontuação trava e o feed congela

Branch: `jp-fix-scoring-stall` (a partir da `main` em `4d1c043`).
Missão: `BRIEF-HORIZON.md`. Este arquivo é atualizado conforme o trabalho avança.

## 1. Diagnóstico (20/12/2026, ~18:00 BRT)

### 1.1 Caminho da pontuação no código

| Etapa | Onde | O que faz com o erro do Groq |
|---|---|---|
| Ritmo e cota | `internal/adapters/llm/ratelimit/ratelimit.go` | Um 429 com `Retry-After` maior que `MaxWait` (60 s) vira `LimitedError` ("groq: rate limited until …"). Toda chamada seguinte falha **na hora** até o horário limite. Esse estado fica só na memória e some quando o container reinicia. |
| Cliente Groq | `internal/adapters/llm/openai/openai.go` (`Chat`) | Absorve até 3 respostas 429 curtas. Uma espera longa (cota diária) fica bloqueada no limitador e devolve `LimitedError`. |
| Análise | `internal/app/analyzer.go:286-296` (`Analyze`) | `retry.Do` tenta 3 vezes com backoff de 0,5 s a 8 s. Contra uma cota diária isso não adianta nada. Depois embrulha o erro como `analyze: groq: rate limited until …` (a linha vista no Render). |
| Estágio de pontuação | `internal/enrich/enrich.go` (`process`, `backfill`, `Run`) | Registra `score failed` no log, grava `last_error` e **não** gasta tentativa (só `ErrInvalidOutput` gasta), então o item continua `raw`. A varredura do banco a cada 10 min (`DefaultBackfillEvery`) põe de novo na fila **todos** os pendentes em ordem `ORDER BY id` (o mais antigo primeiro). |
| Fila | `internal/adapters/store/postgres/ai.go:101` (`PendingScore`) | `status='raw' AND score IS NULL AND score_attempts < 5 ORDER BY id`. |
| Alertas | `internal/opsalerts`, `internal/scheduler` | Só o agendador (coleta e limpeza) manda alerta por e-mail. Falha de pontuação **não gera alerta**: fica só numa linha de log entre centenas. |

**Conclusão sobre o código:** o item que falha não se perde. Ele continua `raw` e a varredura tenta de novo. Por isso a hipótese "o item trava o pipeline" **não se confirma**. O defeito é outro (1.3).

### 1.2 Evidência de produção (endpoints públicos, sem token)

`GET /api/items/{id}` em produção, amostrando o atraso entre coleta e pontuação:

| id | coletado | pontuado | atraso |
|---|---|---|---|
| 1720 | 16/12 07:19 | 16/12 07:21 | 2 min |
| 1740 | 16/12 07:30 | 16/12 09:47 | ~2 h |
| 1760 | 16/12 16:30 | 16/12 19:07 | ~2,5 h |
| 1810 | 17/12 07:30 | 18/12 00:47 | ~17 h |
| 1840 | 17/12 16:30 | 18/12 15:47 | ~23 h |
| 1880 | 18/12 07:12 | 19/12 11:07 | ~28 h (drenagem do Plano B) |
| 1983–2042 | 20/12 | 20/12 17:54–17:59 | só pela drenagem externa (Gemini) |

Observações:
- O atraso **cresce todo dia**. Isso é fila em que chega mais do que sai, não uma falha pontual.
- Os horários de pontuação "quebrados" (04:07, 00:47, 09:07, 15:47) mostram que o worker estava vivo e a varredura de 10 min rodava. Ela pontuava a conta-gotas, quando a cota liberava.
- Volume: cerca de 60 a 70 itens novos por dia (ids 1700 em 15/12 → 1982 em 19/12).
- `fetched_at` não serve como relógio: uma nova coleta da mesma URL atualiza esse campo (o item 1982 tem `fetched_at` depois de `scored_at`).

### 1.3 Causa raiz

**[Provável, falta medir o consumo real de tokens]** O consumo diário de tokens do Groq passou da cota grátis do `openai/gpt-oss-20b` (200K tokens/dia e 8K tokens/min, segundo o comentário verificado em `openai.go`, nov/2026). Esse orçamento é dividido entre a pontuação (~2K tokens/item: prompt de ~650 + conteúdo de até 4000 caracteres + raciocínio "low" + saída), a tradução pt-BR de cada item pontuado e a varredura de tradução. Com cerca de 65 itens por dia mais traduções, a conta fica no limite da cota ou acima dela. Quando a cota acaba:

1. O Groq responde 429 com espera longa, e cada item falha na hora com `LimitedError`.
2. O item continua `raw`, o que está certo. Mas a fila é **FIFO (mais antigo primeiro)** e a vazão diária é menor que a chegada. O item mais novo fica sempre no fim de uma fila que só cresce, o atraso aumenta a cada dia e, para quem lê, **o feed congela**.
3. Não existe avaliador reserva dentro do backend. Ninguém é avisado: não há alerta, só um log `score failed` por item a cada 10 min.

Ou seja: "nunca se recupera sozinha" não quer dizer que o código abandona o item. Quer dizer que a capacidade não alcança a demanda e o sistema não tem como escoar o excesso nem como avisar.

Defeitos secundários que agravam o quadro:
- `retry.Do` gasta 3 tentativas com backoff de segundos contra uma cota de horas. Não traz benefício e enche o log.
- Cada varredura com a cota esgotada percorre a fila inteira e gera um erro por item (40 erros a cada 10 min), sem um "pontuação pausada até X" único e claro.
- A retomada espera o próximo tique fixo de 10 min, em vez de voltar quando a cota libera.

### 1.4 O que falta para passar de [Provável] a [Certeza]

`GET /api/metrics?days=7` (admin) mostra `llm_usage` por dia, tipo e modelo (chamadas e tokens). Com ele dá para conferir se os dias 17 a 20/12 bateram em cerca de 200K tokens. **Precisa do `HORIZON_ADMIN_TOKEN` no `.env` local** (colocado pelo Jpdev).

### 1.5 A "segunda camada" (pergunta do ADENDO-PONTE-1800): resolvida, não é defeito

- O feed e o RSS leem a tabela `feed_view`, e quem a preenche é **só o deduplicador** (`internal/adapters/store/postgres/ai.go:328`). Ele roda no worker quando chega uma mensagem `items.scored` ou na varredura de 10 min (`Deduper.Run`).
- O endpoint do Plano B (`POST /api/items/{id}/score`, PR #11) grava a nota mas **não publica `items.scored`**. Por isso o item drenado espera a próxima varredura do deduplicador, até ~10 min.
- Evidência: às 18:02 os itens 1983 e 2042 estavam `scored`. Às 18:18 estavam `deduped`, e tanto `GET /api/rss/feed.xml` quanto `https://horizon-web-eight.vercel.app/rss.xml` (`X-Vercel-Cache: MISS`) já mostravam itens de 20/12 (o mais novo com `pubDate` 17:26 UTC). **O feed destravou.** Não há defeito no frontend nem no cache da Vercel. Era latência do deduplicador.
- Melhoria opcional, fora deste PR: o handler do Plano B poderia publicar `items.scored` depois de salvar, para o item aparecer na hora. Com a reserva interna (seção 3), o Plano B externo passa a ser exceção.

## 2. Decisões (Jpdev, 20/12 ~18:08)

| Decisão | Escolha | Motivo |
|---|---|---|
| Avaliador reserva | **Cloudflare Workers AI**, `@cf/openai/gpt-oss-20b` | Mesmo modelo do Groq (notas coerentes). Usa `CF_ACCOUNT_ID`/`CF_API_TOKEN`, **que já existem** (embeddings): nenhuma chave nova. |
| Ordem da fila | **Mais novo primeiro** no backfill interno | Com capacidade menor que a demanda, o feed segue com os itens do dia e o backlog espera. O endpoint do PR #11 (`pending-scores`) **continua do mais antigo para o mais novo** (contrato intacto). |

Custo da reserva (doc oficial da Cloudflare, lida em 20/12): 10.000 neurons/dia grátis, zerados às 00:00 UTC e divididos com os embeddings. O `gpt-oss-20b` custa 18.182 neurons por milhão de tokens de entrada e 27.273 por milhão de saída, o que dá ~370K a 550K tokens/dia grátis (conta minha a partir dessas taxas). **No Workers Free o excedente falha (sem cobrança). No Workers Paid o excedente é cobrado** ($0,011 por 1.000 neurons). ⚠ **Pendente do Jpdev: confirmar no painel da Cloudflare em qual plano a conta está.** Para desligar a reserva: `LLM_FALLBACK_PROVIDER=none`.

## 3. Correção

| Mudança | Arquivo |
|---|---|
| Cota longa (`LimitedError`) vira erro **permanente** dentro da chamada: chega de 3 tentativas de 0,5 a 8 s contra um bloqueio de horas. | `internal/adapters/llm/openai/openai.go` |
| Opções de dialeto para APIs compatíveis com OpenAI: `NoJSONMode`, `NoReasoningFormat`, `LegacyMaxTokens` (`max_tokens`). A doc da Cloudflare não garante JSON mode nem `reasoning_format` para esse modelo, e os parsers já extraem o `{...}` do texto. | `openai.go` |
| `fallback.Chain`: qualquer erro do primário (exceto contexto cancelado) leva a mesma requisição à reserva. Registra um `ERROR LLM PRIMARY UNAVAILABLE` na troca e um `INFO` quando o primário volta. `Model()` continua sendo o do primário (a chave do cache não muda). Se os dois falham, o erro junta as duas causas (`errors.As` ainda acha o `LimitedError`). | `internal/adapters/llm/fallback/` |
| Reserva ligada **automaticamente** em produção: primário hospedado (`groq`/`openai`) + credenciais CF presentes. Variáveis `LLM_FALLBACK_*` documentadas; `none` desliga. | `cmd/worker/models.go`, `cmd/worker/main.go`, `docs/deploy.md` |
| **Disjuntor do scorer**: no primeiro erro de indisponibilidade (não conta saída inválida, item removido nem desligamento), a varredura **para**. Um único `ERROR SCORING PAUSED` traz o tamanho da fila e o horário de retomada. A próxima varredura acontece **quando a cota libera** (o `Until` do provedor) ou com backoff de 1, 2, 4… até 10 min. Mensagens NATS que chegam durante a pausa voltam com `NakWithDelay` até o fim dela, sem gastar chamada. Na primeira nota bem-sucedida: `INFO scoring resumed`. O item nunca perde tentativa por indisponibilidade (comportamento que já existia e está mantido). | `internal/enrich/pause.go`, `internal/enrich/enrich.go` |
| Alerta operacional "Pontuação": `job_failed` na pausa e `job_recovered` na volta. Aparece no badge do admin e vai por e-mail se `RESEND_API_KEY` + `RESET_EMAIL_TO` estiverem configurados. Reaproveita tipos que já existem: **nenhuma mudança de contrato** com o horizon-web. | `cmd/worker/alerts.go`, `internal/opsalerts/service.go` |
| Backfill **do mais novo para o mais antigo**. | `internal/adapters/store/postgres/ai.go` (`PendingScore`) |
| O log `score failed` por item passa de `ERROR` para `WARN`: o `ERROR` fica reservado ao evento único de pausa, que é o sinal claro. | `enrich.go` |
| *(após a revisão)* A pausa só termina com uma **nota real**. Item que já tinha nota não conta como "recuperou". | `enrich.go` |
| *(após a revisão)* `StatusError` tipado. **413 e 422** significam que o pedido daquele item foi recusado (`ports.ErrItemRejected`): gasta uma tentativa do item e **não pausa** a fila. Um 400 genérico (parâmetro desconhecido, modelo aposentado) é tratado como queda: pausa e alerta, sem queimar o backlog. Se só um dos dois modelos recusou e o outro estava fora do ar, o resultado conta como queda. | `openai.go`, `ports/ports.go`, `fallback.go` |
| *(após a revisão)* Saída inválida **enquanto a reserva está respondendo** não gasta tentativa. Ainda não validamos que a reserva devolve o formato esperado, então ela não pode fazer o backlog virar `failed`. | `enrich.go`, `fallback.Chain.Degraded` |
| *(após a revisão)* Teto diário da reserva: `LLM_FALLBACK_DAILY_CALLS`, padrão 150 (~7.500 dos 10.000 neurons). Acima do teto, o erro diz "limitado até 00:00 UTC" e a pontuação pausa. | `fallback.go`, `cmd/worker/models.go` |
| *(após a revisão)* A tradução pt-BR (a etapa logo depois da nota e o backfill) usa **só o Groq**. Ela é best-effort e tem backfill próprio, então não gasta o teto que a pontuação precisa. Pontuação e deduplicação continuam usando a reserva: um erro no dedup deixa o item fora do feed. | `cmd/worker/main.go`, `enrich.go` (`TranslateWith`) |
| *(após a revisão)* A contagem da fila no log de pausa usa `count(*)` com timeout de 5 s, em vez de carregar até 100 mil ids sem prazo. O horário de retomada no alerta é mostrado em BRT. | `pause.go`, `ai.go`, `alerts.go` |
| Teste opcional contra a API real da reserva: com as variáveis `CF_ACCOUNT_ID` e `CF_API_TOKEN` definidas no ambiente, rode `HORIZON_LIVE=1 go test ./cmd/worker -run FallbackLive -v` | `cmd/worker/fallback_live_test.go` |

## 4. Verificação

| Verificação | Resultado |
|---|---|
| Teste de regressão `TestScoringPausesOnSpentQuotaAndServesNewestFirst` (Postgres+pgvector e NATS reais): com a cota esgotada, **1** chamada ao modelo (o item mais novo), nenhuma tentativa gasta, os 3 itens continuam na fila, 1 evento de pausa com `Pending=3` e retomada no `Until` do provedor, próxima varredura em 3 min (não em 10). Depois que a cota volta: ordem `item-2,item-1,item-0`, 1 evento de retomada e a próxima varredura volta a ser de 10 min. | [Validado] localmente |
| `fallback_test.go` (7 casos), `TestLimitedErrorIsPermanent`, `TestPlainDialectRequestShape`, `TestBuildFallback`, `TestJobDisplayName` | [Validado] |
| Testes da revisão: `TestPauseEdgeCases` (B1, S1, S2 com Postgres e NATS reais), `TestRejectionNextToAnOutageIsAnOutage`, `TestGeneric400IsNotAnItemRejection`, `TestStatusErrorCarriesTheCode`, `TestDailyCapStopsTheFallback`, `TestDegradedFollowsWhoAnswers`, `TestTranslateStepUsesTranslateWith`, `TestFallbackDailyCalls` | [Validado]. Cada um falhou antes da correção (RED) e passou depois. |
| Testes antigos do scorer (`TestScoreFailuresCountOnlyInvalidOutput`, `TestRunStagesContinuouslyAndStopCleanly` etc.) | [Validado], continuam verdes |
| `go build ./...`, `go vet ./...`, `gofmt` nos arquivos alterados | [Validado] limpos |
| `go test -count=1 ./...` | [Validado] todos os pacotes ok, **exceto** `cmd/supervise` `TestOneChildExitStopsTheOthers`, que **falha igual na `main` limpa** (worktree temporária, mesmo erro). É um problema antigo do Windows (SIGTERM em `sleep`). O pacote e as dependências dele não foram tocados. |
| Reserva Cloudflare contra a API real | **[Não verificável]** aqui: falta `CF_ACCOUNT_ID`/`CF_API_TOKEN` no `.env` local. Pontos de risco: aceitação de `reasoning_effort` e `max_tokens`, e se o raciocínio vem no `content`. Se a reserva falhar em produção, o disjuntor e o alerta continuam valendo (o feed atrasa, mas o problema não fica silencioso). |
| Consumo real de tokens (`GET /api/metrics?days=7`) | **[Não verificável]**: falta `HORIZON_ADMIN_TOKEN` no `.env` local. A causa da seção 1.3 continua [Provável], apoiada no padrão de atraso crescente da 1.2. |

## 5. Revisão independente (subagente revisor, sem acesso à minha autoavaliação)

- **1ª passada:** não aprovada. 1 blocker (B1: alerta falso de recuperação e backoff que não crescia) e should-fix S1 a S6. Correções aplicadas, com testes: B1, S1, S2, S3, S5 e o nit de fuso horário.
- **2ª passada:** B1, S5 e o fuso foram dados como fechados. O revisor encontrou **N1 (blocker)**: um 400 da reserva junto com a cota do Groq esgotada contava como "item rejeitado" e gastaria tentativas durante a queda. Encontrou também **N2**: a tradução gastava o teto diário da reserva.
- **N1 e N2 corrigidos depois da 2ª passada**, com teste RED→GREEN (`TestRejectionNextToAnOutageIsAnOutage`, `TestGeneric400IsNotAnItemRejection`, `TestTranslateStepUsesTranslateWith`). ⚠ **Essas duas correções não passaram por uma 3ª revisão independente**: o harness limita a 2 tentativas. Recomendo uma olhada humana no diff de `fallback.go` (`joinFailures`) e de `openai.go` (`StatusError.Is`).

## 6. Riscos residuais e pendências

| Item | Situação |
|---|---|
| **Reserva Cloudflare nunca chamada de verdade** (dialeto: `reasoning_effort`, `max_tokens`, raciocínio no `content`) | [Não verificável] aqui. Se falhar, o pior caso medido nos testes é: pausa + alerta + itens preservados (sem perda). Rodar o teste opcional (seção 3) com as credenciais CF no `.env` local. |
| **Plano da conta Cloudflare** (Free = excedente falha; Paid = excedente cobrado, ~US$ 0,011 por 1.000 neurons) | Jpdev confirmar no painel. |
| Teto diário da reserva fica **só em memória** e zera quando o container reinicia ou acorda (N3 da revisão). | Aceito por ora. No Free o excesso só falha. No Paid o custo marginal é de centavos por dia. Correção futura: contar a partir de `llm_usage`. |
| `Degraded()` reflete a última resposta do processo, não a de cada item (nit da revisão). | Impacto: uma tentativa a mais ou a menos em oscilação do Groq. Aceito. |
| Cooldown de e-mail por *kind*: o alerta "Pontuação" usa `job_failed`, que pode segurar por até 6 h o e-mail de uma falha de coleta (o badge continua mostrando). | Não alterado, porque mudaria o comportamento dos outros alertas. Candidato a ADR: cooldown por kind+name. |
| Sem teste automatizado: caminho NATS durante a pausa (`NakWithDelay`), laço de timer do `Run`, `alerts.go`. | Coberto por leitura na revisão e não por teste. |
| `cmd/supervise` `TestOneChildExitStopsTheOthers` falha no Windows. | Problema antigo: falha igual na `main`. Não relacionado. |
| Confirmar a causa 1.3 com números (`GET /api/metrics?days=7`). | Precisa do `HORIZON_ADMIN_TOKEN` no `.env` local. |

## 7. Entrega

- 20/12 ~18:45: o Jpdev autorizou **push + PR, sem merge**. O `/prepush` passou: sync, segredos (um falso positivo no texto deste relatório foi corrigido), estático e colisão ok. A suíte rodou em `a655ec9`. **PR #12:** https://github.com/Joao-Pedro-AI-Visionary/horizon-go/pull/12
- ⚠ **O merge é do Jpdev**, depois de revisar `fallback.go` (`joinFailures`) e `openai.go` (`StatusError.Is`). **Ainda NÃO está em produção.** O feed de hoje só destravou por causa da drenagem externa da ponte.
- Depois do merge: conferir no Render se o deploy do commit novo aconteceu. O auto-deploy falhou em 19/12. Se não aconteceu, **é preciso fazer o deploy manual pelo painel** antes de considerar pronto. No log do deploy, procure `llm fallback ready ... fallback=@cf/openai/gpt-oss-20b daily_calls=150`.

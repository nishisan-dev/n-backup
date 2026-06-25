# Plano de Correção de Bugs — n-backup

## Context

Foi solicitado um review do projeto para identificar bugs que precisam ser corrigidos. O n-backup é um
sistema de backup TCP/TLS (~30k LOC Go) com agente e servidor: o agente fatia arquivos em chunks e os
envia por múltiplas conexões paralelas ("flows"); o servidor remonta (assembler/chunkbuffer), commita em
disco e, em fase pós-commit, sincroniza com object storage (S3). Há ainda uma camada de observabilidade
(HTTP/SPA + ring-buffers + JSONL). O trabalho recente endureceu backups paralelos e trocou o timeout
absoluto de flush por um detector de stall por progresso — exatamente as áreas de maior risco.

Foi executada uma **auditoria multi-agente** (16 finders por módulo → verificação adversarial com 1–6
céticos independentes por achado → ranqueamento). Resultado: **42 candidatos**, dos quais **32 confirmados**,
**2 em disputa** e **8 rejeitados** como falso-positivo. Os 8 achados de maior severidade foram
**re-verificados manualmente contra o código real** e procedem. `go vet ./...` passa limpo; este plano
cobre defeitos lógicos/concorrência que o vet não detecta.

Objetivo: corrigir os 32 achados confirmados, cada correção com teste correspondente e commit atômico,
priorizando corrupção/perda de dados/crash/hang/race.

## Estratégia geral

- **Branch:** `fix/auditoria-bugs-2026-06` (uma branch; commits atômicos por subsistema/achado).
- **Testes:** toda mudança de produção acompanha teste novo/atualizado. Concorrência → testes com `-race`.
- **Validação por commit:** `go build ./... && go vet ./... && go test -race ./<pacote-afetado>/...`.
- **Validação final:** `go test -race ./...` + `gofmt -w` nos arquivos tocados (5 já estão com drift:
  `config/server.go`, `objstore/s3.go`, `server/post_commit_helpers.go`, `server/handler_observability.go`,
  `observability/dto.go` — formatar ao tocá-los).
- **Ordem:** P0 (crítico) → P1 (alto) → P2 (médio) → P3 (baixo). Não introduzir fallback para legado.

---

## P0 — Crítico (corrupção de dados)

### C1 — `agent/backup.go`: race de `conn` no resume single-stream + leak de goroutines
**Arquivo:** `internal/agent/backup.go` (~L67, L144-299). **Agrupa 3 achados** (1 crítico + 2 médios), todos no
mesmo loop de resume — corrigir como uma reescrita coesa do ciclo de vida sender/ACK.

- **Bug crítico:** `conn` (decl. L67) é reatribuído no resume (L175) enquanto a goroutine de sender (`conn.Write`
  L217) e a de ACK-reader (`ReadSACK(conn)` L238) capturam a **mesma variável** por closure. No caminho de
  erro `ackDone` (L278) faz `conn.Close()` + `continue` **sem fazer join** do sender; `conn.Close()` não
  desbloqueia um sender parado em `rb.ReadAt` (buffer vazio). Quando o produtor escreve, esse sender
  "fantasma" acorda e escreve na **nova** conexão, concorrente com o novo sender → **dois escritores na mesma
  conexão TLS** (bytes intercalados → backup corrompido) + data race sobre `conn`. `senderDone` (L197/200) é
  criado e **nunca aguardado**.
- **Bug médio (leak):** no retorno por `attemptCtx.Done()` (L266), o produtor (`Stream(ctx,...)`, preso ao ctx
  pai) e o sender não são cancelados/aguardados → vazam até o fim do processo.
- **Bug médio (defer-in-loop):** `defer attemptCancel()` dentro do for (L148) só roda no return da função →
  cada resume acumula um ctx + timer de 24h vivos.

**Fix:** passar a conexão como **argumento** das goroutines (não capturar a variável reatribuível); usar uma
`conn` local por iteração. Antes de iterar/resumir: sinalizar o sender para parar (fechar caminho de leitura
do ring/`ackStop`), **aguardar `<-senderDone` e drenar `ackDone`** para garantir que nenhuma goroutine
sobrevive. Dar ao produtor um contexto cancelável por tentativa (ou fechar `rb` e aguardar `producerDone`) no
caminho de timeout. Trocar `defer attemptCancel()` por `attemptCancel()` explícito ao fim de cada iteração e
em todo `continue`/`return`.
**Teste:** `backup_test.go` — simular resume (conn falha → reconnect) e afirmar via `-race` que (a) só há um
sender por vez, (b) nenhuma goroutine vaza após N resumes (contagem de goroutines/`senderDone` aguardado).

---

## P1 — Alto (perda de dados / crash / hang / race) — 8 commits

### H1 — `server/chunkbuffer.go` + `assembler.go`: drainer escreve em assembler já `Cleanup()`'d (use-after-cleanup)
O drainer é uma **única goroutine global** que sobrevive a cada sessão. A proteção é `abortedSessions`, setado
só via `MarkSessionAborted`, chamado **apenas** no caminho `Aborted` (`handler_parallel.go:322`). Nos caminhos
de **flush-timeout** e **Finalize-error** o handler retorna e o `defer assembler.Cleanup()` roda, mas chunks
da sessão **ainda estão enfileirados** em `cb.slots` → o drainer chama `WriteChunk` num assembler morto:
escreve em fd fechado (perda silenciosa) e, para chunk out-of-order, `chunkPath()→os.MkdirAll` **recria** o
diretório de staging que o `Cleanup` removeu (leak de inodes/disco).
**Fix:** `defer h.chunkBuffer.MarkSessionAborted(assembler)` logo após criar o assembler (sempre dispara antes
do `Cleanup`); **e** adicionar flag atômico `closed` em `ChunkAssembler` (checado sob `ca.mu`) para
`WriteChunk` **rejeitar** chamadas após `Cleanup`/`Finalize` (nunca recriar staging nem escrever em fd fechado).
**Teste:** `chunkbuffer_test.go`/`assembler_test.go` — enfileirar chunks, `Cleanup`, drenar → afirmar erro
limpo e ausência de recriação do diretório.

### H2 — `agent/dispatcher.go:838-865`: detector de SACK-timeout é código morto
Após cada write o sender faz `stream.lastSACKAt.Store(now)` (L841) e, logo abaixo (L847-850), lê o mesmo campo
→ `elapsed ≈ 0` → o bloco que fecha a conn para forçar retry **nunca executa**. O único mecanismo do sender
para detectar peer vivo-mas-mudo (half-open) está morto; a stream fica presa até o timeout externo.
**Fix:** **não** resetar `lastSACKAt` no envio de dados — só o ACK-reader (L985) e o reconnect devem setá-lo.
Armar o timeout apenas quando há bytes não-ACKados (`HasUnackedData()`), evitando falso-positivo no startup.
Usar `d.effectiveSACKTimeout()` (com piso) para consistência com `waitForFinalDrain`.
**Teste:** `dispatcher_test.go` — peer que recebe mas não envia SACK → afirmar que a conn é fechada após o
timeout (e que startup sem dados **não** dispara).

### H3 — `agent/control_channel.go:617-664`: writes do canal de controle sem deadline travam o reconnect
`pingLoop` chama `WriteControlPing/Stats/Progress/AutoScaleStats` direto em `cc.conn` **sem
`SetWriteDeadline`**. `run()` chama `pingLoop()` síncrono (L366) e só fecha `cc.conn` **depois** que ele
retorna (L369-374). Numa conn half-open o `conn.Write` bloqueia para sempre → `pingLoop` nunca retorna →
sem reconnect, sem pings, sem rotação, sem IngestionDone. (O data path já se protege com deadline de 30s em
`dispatcher.writeFrame`.)
**Fix:** `conn.SetWriteDeadline(now + KeepaliveInterval + 5s)` após adquirir `writeMu`, no `case ticker.C` e
em `SendProgress/SendStats/SendRotateACK/SendIngestionDone/SendSlotPark/SendSlotResume`.
**Teste:** `control_channel_test.go` — conn cujo Write bloqueia (writer fake) → afirmar que `pingLoop` retorna
por deadline e `run()` reconecta.

### H4 — `ControlLost` channel: data race (read sem lock vs `resetControlLost` que reatribui o campo)
**Mesma raiz, dois sites** (`handler_parallel.go:291` e `handler_control.go` reassociação). `resetControlLost`
faz `ps.ControlLost = make(chan)` sob `controlLostMu` (L138-143), mas os `select { case <-ps.ControlLost }`
leem o campo **sem** o mutex. Reconnect do control channel durante sessão paralela ativa → race garantido;
pode esperar num canal que nunca fecha (hang até 25h) ou disparar espúrio.
**Fix:** accessor `controlLostChan()` que retorna o canal sob `controlLostMu`; snapshot num local **antes** do
select em ambos os sites. (Opcional melhor: tratar `ControlLost` como write-once + gerar reconexão por
contador de geração/canal dedicado, eliminando a reatribuição do campo.)
**Teste:** teste com `-race` rodando o wait de `handleParallelBackup` junto de `signal+reset`.

### H5 — `observability/event_store.go:197`: `rotate()` pode deixar `s.file == nil` → panic no próximo `Push`
Em erro transitório do reopen (`EMFILE`/`ENOSPC`/`EIO`), `s.file, err = os.OpenFile(...)` seta `s.file=nil`
e retorna; o próximo `Push` faz `s.file.Write(...)` → panic derruba o servidor. **Padrão replicado** em
`active_session_store.go`, `bucket_upload_store.go`, `session_history_store.go`.
**Fix:** no erro do reopen final, best-effort `s.file, _ = os.OpenFile(path, O_CREATE|O_WRONLY|O_APPEND, 0644)`
e guardar `Push` com `if s.file == nil { return }`. Aplicar nas **4** stores.
**Teste:** `event_store_test.go` (+ as outras) — forçar reopen a falhar → afirmar que `Push` não panica.

### H6 — `server/handler_storage.go:163-187` + `handler_parallel.go`: sessões paralelas vazam para sempre
`CleanupExpiredSessions` faz `return true` (pula, nunca deleta) para `PhaseAssembling/Verifying/Uploading`,
assumindo que o handler dono termina. Mas 4 caminhos de erro pós-ingestão em `handler_parallel.go`
(SessionFailed drain ~L385, Finalize-error ~L406, ReadTrailer-error ~L419, Checksum-error ~L428) retornam
**sem `sessions.Delete`** e com fase ainda `Assembling` → entrada nunca é reaped (leak de memória, sessão
"finalizing" eterna na WebUI, contagem inflada).
**Fix:** nesses 4 retornos, `pSession.Phase.Set(PhaseFailed)` + deletar a sessão (reusar o `AfterFunc(3s)
delete` do caminho de sucesso). Defesa em profundidade: `CleanupExpiredSessions` deve reaper fases
pós-ingestão **estagnadas** (ex.: tratar `PhaseFailed` como reapable e/ou impor um deadline absoluto maior).
**Teste:** `server_test.go`/`integration_test.go` — sessão paralela que falha no finalize → afirmar que sai
de `h.sessions`.

### H7 — `server/post_commit.go:176-216`: chave remota achatada → sobrescrita entre agentes
Caminho live monta a chave com **apenas o basename** (`bt.cfg.Prefix + filepath.Base(finalPath)`), descartando
`agent/backup/`. Como um storage (BaseDir) hospeda vários agentes/backups que **compartilham** os mesmos
buckets, dois arquivos com o mesmo timestamp colidem na **mesma chave S3** e se sobrescrevem (perda de dados).
Além disso o sync retroativo (SIGUSR1) usa `RelPath = agent/backup/<ts>` (`sync_storage.go:279/337`), então
sua skip-detection nunca casa com as chaves achatadas → re-upload de tudo + órfãos.
**Fix:** caminho live deve usar o **mesmo esquema** do retroativo: `relPath := Rel(storageInfo.BaseDir,
finalPath)`; `remotePath := bt.cfg.Prefix + relPath` (idem para mirror-delete dos rotated, passando-os como
relativos). Plumbar `BaseDir`/subdir `agent/backup` no orchestrator.
**Teste:** `post_commit_test.go` — dois agentes, mesmo timestamp → afirmar 2 chaves distintas; afirmar que a
chave live casa com a do retroativo.

### H8 — `server/post_commit.go:272-297`: `rotateBucket` retém sobre o prefixo inteiro → apaga backups de outros agentes
Lista tudo sob `bt.cfg.Prefix`, ordena e deleta além de `Retain`, **sem escopo por agent/backup**. Em
**offload** (que apaga o arquivo local — bucket vira cópia primária), a rotação após o agente A apaga
backups offloadados do agente B → **perda permanente**. Idem archive.
**Fix:** escopar a rotação ao subpath `Prefix + <agent>/<backup>/` (após adotar o esquema relativo do H7),
aplicando `Retain` dentro desse subconjunto — espelhando o `Rotate` local por `agentDir`.
**Teste:** `post_commit_test.go` — 2 agentes no mesmo prefixo → afirmar que a rotação de A **não** apaga
objetos de B.

### H9 — `config/agent.go`: `ParseByteSize` overflow silencioso + `buffer_size` sem validação
**Agrupa 2 achados.** `ParseByteSize` (L378-386) faz `num * sfx.m` sem checar overflow → valores absurdos/
negativos aceitos com `err=nil` (afeta `buffer_size`, `chunk_size`, `chunk_buffer.size`,
`assembler_pending_mem_limit`, `bandwidth_limit`). E `resume.buffer_size` (L307-315) não tem validação de
positividade/mínimo → `"0"` cria `RingBuffer(0)` → **divisão por zero** no primeiro write (`% rb.size`),
crashando todo backup; negativo → `makeslice: len out of range`.
**Fix:** em `ParseByteSize`, rejeitar negativo e detectar overflow antes do retorno
(`if num != 0 && num > math.MaxInt64/sfx.m { erro }`), inclusive no branch de número puro. Validar
`buffer_size > 0` e `>= chunk_size` (parsear chunk_size antes), espelhando o que já existe para `chunk_size`.
**Teste:** `config_test.go` — table-driven com overflow, negativo, zero, `< chunk_size` → afirmar erro de load.

---

## P2 — Médio (leaks / robustez) — 5 commits

### M1 — `server/chunkbuffer.go`: crescimento ilimitado de `sync.Map` (sessionBytes/failedSessions/abortedSessions)
Nenhum dos 3 mapas por-sessão é limpo ao fim (exceto `sessionBytes` no sucesso/empty do Flush). `failedSessions`
e `abortedSessions` crescem para sempre; `sessionBytes` vaza em abort-sem-flush.
**Fix:** `ChunkBuffer.ForgetSession(assembler)` que deleta a chave dos 3 mapas; chamar via `defer` em
`handleParallelBackup` (após `Cleanup`/`MarkSessionAborted` do H1, quando o assembler não é mais referenciado).
**Teste:** afirmar que os mapas voltam a 0 entradas após sessão (sucesso e abort).

### M2 — `server/chunkbuffer.go`: backoff inline do drainer global trava `Flush` de sessão concorrente
Um único drainer serial: em falha de `WriteChunk`, `drainSlot` faz `sleep` inline com backoff (100+200+400ms)
→ paralisa a drenagem de **outras** sessões, podendo disparar o stall-detector do `Flush` delas (falso
positivo). **Relacionado ao achado low de falso-positivo do stall-detector** (mesma raiz: drainer global injusto).
**Fix:** não dormir dentro do drainer compartilhado — requeue não-bloqueante do slot com deadline e seguir
drenando os demais (ou retry por-sessão fora do drainer). Ajustar a detecção de stall do `Flush` para
considerar "stalled" só quando `cb.totalDrained` global também não avança (drainer realmente ocioso).
**Teste:** duas sessões, uma com I/O lento → afirmar que o `Flush` da saudável não é abortado por falso stall.

### M3 — `agent/dispatcher.go:1067-1098`: check-then-act não-atômico em `DeactivateStream`/`ActivateStream`
`if !stream.active.Load()` seguido de `Store(false)` + `AddInt32(-1)` não é atômico → dois callers podem
decrementar `activeCount` em dobro (autoscaler).
**Fix:** `stream.active.CompareAndSwap(true,false)` como guarda e só `AddInt32(-1)` se o CAS suceder;
simetricamente `CompareAndSwap(false,true)` em `ActivateStream` antes do `+1`.
**Teste:** `dispatcher_test.go`/`autoscaler_test.go` — N goroutines chamando Deactivate no mesmo stream →
afirmar `activeCount` correto sob `-race`.

### M4 — `objstore/stall_reader.go:47-72`: cancelamento espúrio (race timer-fire vs `Read`-Reset)
`time.AfterFunc` roda em goroutine concorrente ao `Read`. Janela TOCTOU: o callback dispara e bloqueia em
`mu.Lock` que o `Read` detém; o `Read` faz `Reset`, libera; o callback então cancela um upload **saudável**.
**Fix:** token de geração — `lastReadGen int64` incrementado sob lock a cada `Read` com `n>0`; capturar a
geração ao agendar e, no callback, no-op se a geração mudou (ou usar epoch comparado dentro do lock).
**Teste:** `stall_reader_test.go` — simular Read que reseta concorrente ao fire → afirmar que não cancela.

### M5 — `agent/scanner.go:117-126`: padrões de exclude `/**` multi-segmento não excluem nada
`isExcluded` trata `/**` casando o prefixo via `filepath.Match` contra **componentes individuais**. Quando o
prefixo contém separador (`var/log/**` → `var/log`), nunca casa um componente único → exclude silenciosamente
ineficaz (risco: backup inclui o que deveria excluir).
**Fix:** para `/**` (e trailing-slash) cujo prefixo contém separador, casar o prefixo contra o `relPath`
(e seus sub-paths iniciais) com `strings.HasPrefix(relPath, prefix+"/")`, não por componente.
**Teste:** `scanner_test.go` — `var/log/**` exclui `var/log/x/y.log`.

---

## P3 — Baixo (qualidade/robustez) — 12 achados

Agrupar em commits coesos por subsistema; cada um com teste quando aplicável.

**Agent — control/protocol/cmd:**
- **L1 `control_channel.go:469-664`** — morte do reader não sinaliza o writer de forma confiável (`done`
  unbuffered + send não-bloqueante perdido). Fix: `done` buffered(1) **ou** `close(done)` once; e/ou `run()`
  fechar `cc.conn` proativamente. Teste.
- **L2 `control_channel.go:550-580`** — goroutine de Rotate pode mandar `ControlRotateACK` numa conn
  reconectada diferente. Fix: capturar a conn no dispatch do rotate e escrever o ACK nessa conn (no-op se
  substituída). Teste.
- **L3 `protocol/reader.go` (L56/221/340)** — `ReadHandshake/ReadResume/ReadParallelJoin` exigem versão
  **exata** `0x07`, quebrando forward-compat (server usa `< ProtocolVersion`). Fix: alinhar para
  `version < ProtocolVersion`. Teste.
- **L4 `cmd/nbackup-server/main.go:47-59`** — segundo SIGTERM/SIGINT ignorado (handler lê 1 sinal e sai). Fix:
  `signal.NotifyContext(...)`. **L5 `cmd/nbackup-agent/main.go:39-46`** — `--once` sem signal handler (Ctrl-C
  abandona control channel/sessão). Fix: `signal.NotifyContext` no branch `--once`. (Commit conjunto.)

**Agent — daemon/scheduler/dscp:**
- **L6 `agent/daemon.go:108-119`** — SIGHUP reload vaza `ControlChannel`/`SystemMonitor` quando `NewScheduler`
  falha. Fix: `controlCh.Stop()` (e teardown) no caminho de erro.
- **L7 `agent/stats_reporter.go:136-149` (+ `scheduler.go`)** — `next_scheduled_name` errado por assumir
  ordem posicional de `cron.Entries()`. Fix: guardar `cron.EntryID` por `BackupJob` e casar por ID. Teste.
- **L8 `agent/scheduler.go:165-181`** — `BackupJobResult` nunca preenche `BytesTransferred/ObjectsCount` e
  descarta `HandshakeRTT`. Fix: `RunBackup` retorna bytes/objects; `executeJob` preserva `HandshakeRTT`.
- **L9 `agent/dscp.go:60-78`** — DSCP só IPv4 (`IP_TOS`); silenciosamente não aplicado em IPv6. Fix: detectar
  família e usar `IPPROTO_IPV6/IPV6_TCLASS` quando IPv6. Teste.

**Server:**
- **L10 `server/server.go:56-67,204-226`** — race: ponteiros das stores de observabilidade atribuídos em
  `startWebUI` enquanto a goroutine de cleanup (iniciada antes) os lê. Fix: atribuir as stores **antes** de
  lançar qualquer goroutine que as leia (mover construção para antes do cleanup em `Run`/`RunWithListener`).
- **L11 `server/handler_observability.go:452-457`** — MBps por-stream usa contador nunca resetado quando
  `flow_rotation` e `stream_stats` estão off (default). Fix: rastrear bytes por intervalo (swap em `TickBytes`)
  independente das features.
- **L12 `server/handler_parallel.go:288-358` (+ `handler_control.go`)** — `IngestionDone` entregue durante o
  grace de ControlLost pode perder para o abort. Fix: após o grace timer, checagem final não-bloqueante de
  `IngestionDone` (`select { case <-IngestionDone: prossegue; default: aborta }`).
- **(L13: falso-positivo do stall-detector por drainer global)** já endereçado junto de **M2**.

---

## Em disputa — investigar antes de corrigir (2 achados)

- **`agent/dispatcher.go:962-1008,1067-1077`** — "ACK-readers concorrentes / leak + double-count de
  `drainBytes` em reconnect/rotation". Verificadores divididos (1/3 e 3/6): o reader antigo **deveria** sair
  quando `reconnectStream` fecha a conn antiga, mas há janela onde dois readers coexistem e o novo
  inicializa `lastBaseOffset` podendo re-contar deltas. **Ação:** investigar; se confirmado, adicionar
  mecanismo de stop/geração ao `startACKReader` (parar o reader anterior antes de iniciar o novo). Como C1/H2
  já tocam o ciclo de ACK-readers, avaliar junto.

---

## Verificação end-to-end

1. **Por commit:** `go build ./... && go vet ./... && go test -race ./<pacote>/...`.
2. **Suite completa:** `go test -race ./...` (deve passar 100%; parar e reportar à primeira falha,
   conforme CLAUDE.md §3.3 — não contornar testes).
3. **Concorrência (C1, H1–H4, M3, M4, L1):** os testes-alvo devem rodar sob `-race` e falhar **antes** do fix
   (red) e passar **depois** (green).
4. **post_commit (H7/H8):** testes com mock backend (`objstore/mock.go`) afirmando esquema de chave relativo e
   rotação escopada por agent/backup; rodar `integration_test.go`.
5. **Crash/leak (H5, H6, M1):** testes afirmando ausência de panic e reaping/limpeza de mapas/sessões.
6. **Formatação:** `gofmt -l` deve ficar vazio nos arquivos tocados.
7. **Manual (opcional):** subir `nbackup-server` + `nbackup-agent` com 1 storage/2 agentes e bucket mock para
   validar H7/H8 e o ciclo de resume (C1) ponta a ponta.

## Notas de execução
- Manter commits atômicos (1 responsabilidade lógica) para `git revert` cirúrgico; mensagens na voz do time,
  sem referências ao agente.
- Não usar fallback para legado: nos pontos to-be (esquema de chave relativo, validação de config, ciclo
  sender/ACK) aplicar a forma definitiva.
- Atualizar `CHANGELOG.md` e, se a correção alterar contrato/fluxo (H7/H8 mudam o layout de chaves no bucket),
  atualizar `docs/` conforme CLAUDE.md §7.

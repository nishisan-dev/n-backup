// Copyright (c) 2025 Nishisan. All rights reserved.
// Use of this source code is governed by the N-Backup License (Non-Commercial Evaluation)
// that can be found in the LICENSE file.

package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nishisan-dev/n-backup/internal/config"
)

// avgSlotSize é o tamanho médio assumido de um chunk para dimensionar o canal
// de slots em número de entradas (não impacta o limite real de bytes).
const avgSlotSize = 1 * 1024 * 1024 // 1MB

// drainPollInterval é o intervalo de polling do drainer quando drain_ratio > 0.
const drainPollInterval = 5 * time.Millisecond

// chunkBufferStallInterval é o intervalo entre verificações de progresso no Flush.
// Se nenhum byte for drenado neste intervalo, o flush é considerado travado.
// Var (não const) para permitir override em testes.
var chunkBufferStallInterval = 30 * time.Second

// chunkBufferMaxFlushTimeout é o safety net absoluto para o flush.
// Mesmo com progresso contínuo, o flush não pode exceder este limite.
// Var (não const) para permitir override em testes.
var chunkBufferMaxFlushTimeout = 30 * time.Minute

// chunkBufferPushTimeout é o tempo máximo que Push aguarda por espaço livre no
// canal de slots antes de retornar backpressure ao chamador.
const chunkBufferPushTimeout = 5 * time.Second

// drainSlotMaxRetries é o número de tentativas que drainSlot faz ao WriteChunk
// falhar antes de marcar a sessão como permanentemente falhada.
const drainSlotMaxRetries = 3

// drainSlotBaseBackoff é o intervalo base para backoff exponencial no retry de drainSlot.
const drainSlotBaseBackoff = 100 * time.Millisecond

// drainSlotMaxBackoff limita o sleep por tentativa no drainSlot. Como o drainer é
// único e compartilhado, um backoff longo numa sessão com I/O lento bloquearia a
// drenagem de todas as outras sessões (head-of-line blocking).
const drainSlotMaxBackoff = 100 * time.Millisecond

// chunkSlot representa um chunk em trânsito no buffer de memória.
type chunkSlot struct {
	globalSeq uint32
	data      []byte
	assembler *ChunkAssembler
	onDrained func(uint32)
}

// ChunkBufferStats contém métricas instantâneas do buffer de chunks.
type ChunkBufferStats struct {
	Enabled            bool
	CapacityBytes      int64
	InFlightBytes      int64
	FillRatio          float64
	TotalPushed        int64
	TotalDrained       int64
	TotalFallbacks     int64
	BackpressureEvents int64
	DrainRatio         float64
	DrainRateMBs       float64 // taxa de drenagem em MB/s (janela deslizante ~5s)
}

// ChunkBuffer é um buffer de chunks em memória global e compartilhado entre
// sessões paralelas. Funciona como um filesystem virtual em memória:
// cada chunk é escrito por inteiro antes de ser considerado "aceito".
//
// Comportamento por drain_ratio (configurado via DrainRatioRaw):
//   - 0.0: write-through — assim que o chunk é fechado no buffer, inicia o drain
//   - 0.0–1.0: drena quando inFlightBytes/sizeRaw >= drain_ratio
//
// Fallback: se o chunk for maior que o espaço disponível, é entregue diretamente
// ao assembler (que persiste conforme seu assembler_mode: lazy=staging, eager=append).
//
// Flush() é scoped por sessão (por *ChunkAssembler): aguarda apenas os chunks
// daquela sessão serem drenados, sem bloquear sessões concorrentes.
type ChunkBuffer struct {
	sizeRaw    int64   // capacidade total em bytes (imutável)
	drainRatio float64 // limiar de fill para acionar drain (0.0 a 1.0)
	logger     *slog.Logger

	slots       chan chunkSlot // canal com slots de chunks pendentes
	drainSignal chan struct{}  // sinal para drain imediato

	// inFlightBytes rastreia bytes reservados (global, para Stats e fallback check).
	// FIX #2: modificado via CAS para evitar race na reserva de capacidade.
	inFlightBytes atomic.Int64

	// sessionBytes rastreia bytes em voo por sessão (*ChunkAssembler → *atomic.Int64).
	// FIX #1: permite Flush() aguardar apenas os bytes da sessão solicitante.
	sessionBytes sync.Map

	// failedSessions rastreia sessões que sofreram falha permanente de drain.
	// Mapeamento: *ChunkAssembler → error.
	// Consultado pelo handler antes de Finalize() via SessionFailed().
	failedSessions sync.Map

	// abortedSessions rastreia sessões abortadas via MarkSessionAborted.
	// Mapeamento: *ChunkAssembler → true.
	// Chunks dessas sessões são descartados no drain para evitar
	// I/O errors em diretórios já removidos.
	abortedSessions sync.Map

	// Métricas atômicas
	totalPushed        atomic.Int64
	totalDrained       atomic.Int64
	totalFallbacks     atomic.Int64
	backpressureEvents atomic.Int64

	// Snapshot para cálculo lazy de drain rate (janela deslizante ~5s).
	// drainSnapMu protege drainSnapTs e drainSnapVal.
	drainSnapMu  sync.Mutex
	drainSnapTs  time.Time
	drainSnapVal int64   // valor de totalDrained no momento do snapshot
	drainRateVal float64 // último drain rate calculado (MB/s)
}

// NewChunkBuffer cria um ChunkBuffer com base na configuração.
// Retorna nil quando o buffer está desabilitado (SizeRaw == 0).
func NewChunkBuffer(cfg config.ChunkBufferConfig, logger *slog.Logger) *ChunkBuffer {
	if cfg.SizeRaw <= 0 {
		return nil
	}

	capacity := cfg.ChannelSlots
	if capacity <= 0 {
		capacity = int(cfg.SizeRaw / avgSlotSize)
	}
	if capacity < 2 {
		capacity = 2
	}

	drainRatio := cfg.DrainRatioRaw

	logger.Info("chunk buffer initialized",
		"capacity_bytes_mb", cfg.SizeRaw/(1024*1024),
		"channel_slots", capacity,
		"drain_ratio", drainRatio,
	)

	return &ChunkBuffer{
		sizeRaw:     cfg.SizeRaw,
		drainRatio:  drainRatio,
		logger:      logger,
		slots:       make(chan chunkSlot, capacity),
		drainSignal: make(chan struct{}, 1),
	}
}

// Enabled retorna true quando o buffer está ativo.
func (cb *ChunkBuffer) Enabled() bool {
	return cb != nil
}

// getSessionCounter retorna (criando se necessário) o contador atômico de bytes
// em voo para uma sessão específica, identificada pelo ponteiro do assembler.
func (cb *ChunkBuffer) getSessionCounter(a *ChunkAssembler) *atomic.Int64 {
	v, _ := cb.sessionBytes.LoadOrStore(a, &atomic.Int64{})
	return v.(*atomic.Int64)
}

// loadSessionCounter retorna o contador de bytes em voo da sessão sem criar
// entrada nova no mapa.
func (cb *ChunkBuffer) loadSessionCounter(a *ChunkAssembler) (*atomic.Int64, bool) {
	if a == nil {
		return nil, false
	}
	v, ok := cb.sessionBytes.Load(a)
	if !ok {
		return nil, false
	}
	counter, ok := v.(*atomic.Int64)
	if !ok {
		return nil, false
	}
	return counter, true
}

// Push tenta inserir um chunk no buffer em memória.
//
// FIX #2 — Race condition: a reserva de bytes usa um loop CAS para garantir
// atomicidade entre a verificação de capacidade e o incremento de inFlightBytes.
//
// Se o chunk não couber, usa fallback direto ao assembler.
// Se drain_ratio == 0, sinaliza drenagem imediata após inserção.
//
// Retorna buffered=true quando o chunk ficou enfileirado no buffer e ainda
// depende do drainer para ser concluído no assembler.
func (cb *ChunkBuffer) Push(globalSeq uint32, data []byte, assembler *ChunkAssembler, onDrained func(uint32)) (buffered bool, err error) {
	dataLen := int64(len(data))

	// FIX #2: reserva de bytes via CAS — evita race entre goroutines concorrentes.
	// Loop até conseguir reservar atomicamente ou determinar que não há espaço.
	for {
		current := cb.inFlightBytes.Load()
		available := cb.sizeRaw - current
		if dataLen > available {
			// Fallback: chunk não cabe — entrega diretamente ao assembler.
			cb.logger.Debug("chunk buffer fallback: chunk exceeds available capacity",
				"globalSeq", globalSeq,
				"chunkBytes", dataLen,
				"availableBytes", available,
			)
			cb.totalFallbacks.Add(1)
			if err := assembler.WriteChunk(globalSeq, bytes.NewReader(data), dataLen); err != nil {
				return false, err
			}
			if onDrained != nil {
				onDrained(globalSeq)
			}
			return false, nil
		}
		if cb.inFlightBytes.CompareAndSwap(current, current+dataLen) {
			// Reserva atômica bem-sucedida.
			break
		}
		// CAS falhou: outro goroutine modificou inFlightBytes — tenta novamente.
	}

	// Incrementa contador da sessão (para Flush scoped — FIX #1).
	cb.getSessionCounter(assembler).Add(dataLen)

	slot := chunkSlot{
		globalSeq: globalSeq,
		data:      data,
		assembler: assembler,
		onDrained: onDrained,
	}

	// Tenta enviar ao canal com timeout de backpressure.
	select {
	case cb.slots <- slot:
		cb.totalPushed.Add(1)
	case <-time.After(chunkBufferPushTimeout):
		// Backpressure: desfaz reserva e retorna erro.
		cb.inFlightBytes.Add(-dataLen)
		cb.getSessionCounter(assembler).Add(-dataLen)
		cb.backpressureEvents.Add(1)
		return false, fmt.Errorf("chunk buffer full after %s (backpressure): seq %d",
			chunkBufferPushTimeout, globalSeq)
	}

	// Aciona o drainer conforme o drain_ratio.
	if cb.drainRatio == 0 {
		cb.signalDrain()
	} else {
		fillRatio := float64(cb.inFlightBytes.Load()) / float64(cb.sizeRaw)
		if fillRatio >= cb.drainRatio {
			cb.signalDrain()
		}
	}

	return true, nil
}

// signalDrain envia um sinal não-bloqueante ao drainer.
func (cb *ChunkBuffer) signalDrain() {
	select {
	case cb.drainSignal <- struct{}{}:
	default:
	}
}

// StartDrainer inicia a goroutine de drenagem. Deve ser chamada uma única vez.
func (cb *ChunkBuffer) StartDrainer(ctx context.Context) {
	go cb.drainLoop(ctx)
}

// drainLoop gerencia o ciclo de vida do drainer.
func (cb *ChunkBuffer) drainLoop(ctx context.Context) {
	cb.logger.Info("chunk buffer drainer started", "drain_ratio", cb.drainRatio)

	ticker := time.NewTicker(drainPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			cb.drainAll()
			cb.logger.Info("chunk buffer drainer stopped")
			return

		case <-cb.drainSignal:
			cb.drainAll()

		case <-ticker.C:
			if cb.drainRatio > 0 {
				fillRatio := float64(cb.inFlightBytes.Load()) / float64(cb.sizeRaw)
				if fillRatio >= cb.drainRatio {
					cb.drainAll()
				}
			}
		}
	}
}

// drainAll consome todos os slots disponíveis no momento no canal.
func (cb *ChunkBuffer) drainAll() {
	for {
		select {
		case slot := <-cb.slots:
			cb.drainSlot(slot)
		default:
			return
		}
	}
}

// drainSlot entrega um único slot ao assembler de destino e libera os bytes reservados.
//
// FIX: Retry com backoff exponencial antes de marcar sessão como falhada.
// Anteriormente o erro era apenas logado e o chunk descartado silenciosamente,
// causando "missing chunk seq N in lazy assembly" horas depois na finalização.
func (cb *ChunkBuffer) drainSlot(slot chunkSlot) {
	// Guard: sessão abortada — descarta chunk silenciosamente.
	// Evita cascade de I/O errors em diretórios já removidos.
	if _, aborted := cb.abortedSessions.Load(slot.assembler); aborted {
		cb.releaseSlotBytes(slot)
		return
	}

	var lastErr error
	for attempt := 0; attempt < drainSlotMaxRetries; attempt++ {
		err := slot.assembler.WriteChunk(slot.globalSeq, bytes.NewReader(slot.data), int64(len(slot.data)))
		if err == nil {
			lastErr = nil
			break
		}
		// Assembler já encerrado (Finalize/Cleanup): a sessão terminou e ninguém
		// aguarda este chunk. Descarta sem retry e sem marcar falha — evita
		// escrever em fd fechado / recriar staging removido (use-after-cleanup).
		if errors.Is(err, ErrAssemblerClosed) {
			cb.releaseSlotBytes(slot)
			return
		}
		lastErr = err
		cb.logger.Warn("chunk buffer drain retry",
			"globalSeq", slot.globalSeq,
			"attempt", attempt+1,
			"error", err,
		)
		backoff := drainSlotBaseBackoff * time.Duration(1<<attempt)
		if backoff > drainSlotMaxBackoff {
			backoff = drainSlotMaxBackoff
		}
		time.Sleep(backoff)
		// Sessão pode ter sido abortada durante o backoff — não insiste.
		if _, aborted := cb.abortedSessions.Load(slot.assembler); aborted {
			cb.releaseSlotBytes(slot)
			return
		}
	}
	if lastErr != nil {
		cb.logger.Error("chunk buffer drain FAILED permanently — session will be aborted",
			"globalSeq", slot.globalSeq,
			"session", slot.assembler.sessionID,
			"error", lastErr,
		)
		cb.failedSessions.Store(slot.assembler, lastErr)
	} else if slot.onDrained != nil {
		slot.onDrained(slot.globalSeq)
	}

	cb.releaseSlotBytes(slot)
}

// releaseSlotBytes libera os bytes reservados de um slot drenado (global e por
// sessão) e incrementa totalDrained. Usa loadSessionCounter para NÃO recriar a
// entrada de sessão no mapa — essencial quando ForgetSession já a removeu, evitando
// re-leak do mapa sessionBytes por um drain tardio.
func (cb *ChunkBuffer) releaseSlotBytes(slot chunkSlot) {
	dataLen := int64(len(slot.data))
	cb.inFlightBytes.Add(-dataLen)
	if counter, ok := cb.loadSessionCounter(slot.assembler); ok {
		counter.Add(-dataLen)
	}
	cb.totalDrained.Add(1)
}

// SessionBytes retorna quantos bytes desta sessão estão atualmente no buffer.
// Retorna 0 se a sessão não tiver entradas no mapa (nunca usou o buffer ou já foi limpa).
func (cb *ChunkBuffer) SessionBytes(a *ChunkAssembler) int64 {
	if cb == nil || a == nil {
		return 0
	}
	counter, ok := cb.loadSessionCounter(a)
	if !ok {
		return 0
	}
	return counter.Load()
}

// SessionFailed verifica se a sessão identificada pelo assembler sofreu falha
// permanente de drenagem. Retorna o erro da falha ou nil se a sessão está saudável.
// Deve ser consultado pelo handler antes de Finalize() para evitar
// "missing chunk seq" causado por chunks descartados silenciosamente.
func (cb *ChunkBuffer) SessionFailed(assembler *ChunkAssembler) error {
	if cb == nil {
		return nil
	}
	if v, ok := cb.failedSessions.Load(assembler); ok {
		return v.(error)
	}
	return nil
}

// MarkSessionAborted sinaliza que chunks desta sessão devem ser descartados
// no drain em vez de escritos, evitando I/O errors em diretórios já removidos.
// Deve ser chamado quando a sessão é abortada (ex: chunk irrecuperável).
// Thread-safe: pode ser chamado de qualquer goroutine.
func (cb *ChunkBuffer) MarkSessionAborted(assembler *ChunkAssembler) {
	if cb == nil || assembler == nil {
		return
	}
	cb.abortedSessions.Store(assembler, true)
}

// ForgetSession remove as entradas por-sessão dos mapas internos (sessionBytes,
// failedSessions, abortedSessions). Deve ser chamada quando a sessão termina, após
// o Cleanup do assembler, para evitar crescimento ilimitado desses sync.Map ao
// longo da vida do servidor. Um drain tardio não recria sessionBytes (releaseSlotBytes
// usa loadSessionCounter) e é descartado pelo guard de assembler closed.
func (cb *ChunkBuffer) ForgetSession(assembler *ChunkAssembler) {
	if cb == nil || assembler == nil {
		return
	}
	cb.sessionBytes.Delete(assembler)
	cb.failedSessions.Delete(assembler)
	cb.abortedSessions.Delete(assembler)
}

// drainRateMBs calcula a taxa de drenagem em MB/s com janela deslizante de ~5s.
// O cálculo é lazy: feito na chamada de Stats(), sem goroutine extra.
// Usa um snapshot protegido por Mutex — baixa contenção pois chamado a cada 2s.
func (cb *ChunkBuffer) drainRateMBs() float64 {
	cb.drainSnapMu.Lock()
	defer cb.drainSnapMu.Unlock()

	now := time.Now()
	currentDrained := cb.totalDrained.Load()

	// Inicializa o snapshot na primeira chamada.
	if cb.drainSnapTs.IsZero() {
		cb.drainSnapTs = now
		cb.drainSnapVal = currentDrained
		cb.drainRateVal = 0
		return 0
	}

	// Só recalcula se a janela de ~5s passou (pelo menos 1s para evitar divisão instável).
	dt := now.Sub(cb.drainSnapTs).Seconds()
	if dt < 1.0 {
		return cb.drainRateVal
	}

	// Cada slot drenado representa avgSlotSize bytes em média — usamos bytes reais
	// acumulados via totalDrained × avgSlotSize como estimativa simples.
	// Nota: totalDrained conta slots (chunks), não bytes. A estimativa por slot
	// é conservadora mas suficiente para indicação visual na UI.
	deltaSlots := currentDrained - cb.drainSnapVal
	rateMBs := float64(deltaSlots) * float64(avgSlotSize) / dt / (1024 * 1024)

	cb.drainSnapTs = now
	cb.drainSnapVal = currentDrained
	cb.drainRateVal = rateMBs
	return rateMBs
}

// Flush aguarda que todos os chunks da sessão identificada por assembler sejam
// drenados completamente para o assembler.
//
// Stall detector: em vez de um deadline absoluto, monitora progresso a cada
// chunkBufferStallInterval. Se nenhum byte for drenado no intervalo, o flush
// falha imediatamente (I/O travado). Se houver progresso, continua aguardando
// até completar ou atingir chunkBufferMaxFlushTimeout (safety net).
//
// Flush é scoped por sessão: não aguarda bytes de outras sessões,
// eliminando o risco de bloquear sessões concorrentes.
//
// Deve ser chamado antes de assembler.Finalize() para garantir integridade.
func (cb *ChunkBuffer) Flush(assembler *ChunkAssembler) error {
	if cb == nil {
		return nil
	}

	counter, ok := cb.loadSessionCounter(assembler)
	if !ok {
		// Nenhum chunk desta sessão passou pelo buffer (ou já foi limpo).
		return nil
	}
	if counter.Load() == 0 {
		// Evita reter entrada vazia da sessão no mapa.
		cb.sessionBytes.Delete(assembler)
		return nil
	}

	// Força drain imediato independente do ratio.
	cb.signalDrain()

	start := time.Now()
	prevRemaining := counter.Load()
	prevTotalDrained := cb.totalDrained.Load()
	stallCheckAt := time.Now().Add(chunkBufferStallInterval)

	for {
		remaining := counter.Load()
		if remaining == 0 {
			cb.sessionBytes.Delete(assembler)
			return nil
		}

		// Safety net: limite absoluto mesmo com progresso.
		elapsed := time.Since(start)
		if elapsed >= chunkBufferMaxFlushTimeout {
			return fmt.Errorf("chunk buffer flush exceeded max timeout %s: %d bytes still in flight (elapsed %s)",
				chunkBufferMaxFlushTimeout, remaining, elapsed.Round(time.Second))
		}

		// Stall detection: verifica progresso a cada intervalo. Só declara stall se
		// NEM esta sessão progrediu NEM o drainer global drenou qualquer chunk no
		// intervalo. O drainer é único e compartilhado: se ele está ocupado drenando
		// OUTRA sessão (totalDrained avançou), esta apenas aguarda sua vez — não é um
		// stall real. Isso elimina o falso-positivo em que o backoff de uma sessão
		// lenta abortava o Flush de uma sessão saudável.
		if time.Now().After(stallCheckAt) {
			totalDrained := cb.totalDrained.Load()
			drainerIdle := totalDrained == prevTotalDrained
			if remaining >= prevRemaining && drainerIdle {
				return fmt.Errorf("chunk buffer flush stalled: no progress in %s (%d bytes remaining, drainer idle)",
					chunkBufferStallInterval, remaining)
			}
			if remaining < prevRemaining {
				cb.logger.Info("flush in progress",
					"bytes_remaining", remaining,
					"bytes_drained_interval", prevRemaining-remaining,
					"elapsed", elapsed.Round(time.Second),
				)
			}
			prevRemaining = remaining
			prevTotalDrained = totalDrained
			stallCheckAt = time.Now().Add(chunkBufferStallInterval)
		}

		cb.signalDrain()
		time.Sleep(drainPollInterval)
	}
}

// Stats retorna um snapshot das métricas globais do buffer.
func (cb *ChunkBuffer) Stats() ChunkBufferStats {
	if cb == nil {
		return ChunkBufferStats{Enabled: false}
	}
	inFlight := cb.inFlightBytes.Load()
	var fillRatio float64
	if cb.sizeRaw > 0 {
		fillRatio = float64(inFlight) / float64(cb.sizeRaw)
	}
	return ChunkBufferStats{
		Enabled:            true,
		CapacityBytes:      cb.sizeRaw,
		InFlightBytes:      inFlight,
		FillRatio:          fillRatio,
		TotalPushed:        cb.totalPushed.Load(),
		TotalDrained:       cb.totalDrained.Load(),
		TotalFallbacks:     cb.totalFallbacks.Load(),
		BackpressureEvents: cb.backpressureEvents.Load(),
		DrainRatio:         cb.drainRatio,
		DrainRateMBs:       cb.drainRateMBs(),
	}
}

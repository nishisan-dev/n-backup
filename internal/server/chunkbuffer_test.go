// Copyright (c) 2025 Nishisan. All rights reserved.
// Use of this source code is governed by the N-Backup License (Non-Commercial Evaluation)
// that can be found in the LICENSE file.

package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nishisan-dev/n-backup/internal/config"
)

// TestChunkAssembler_WriteChunkAfterCleanupRejected garante que WriteChunk após
// Cleanup é rejeitado com ErrAssemblerClosed e não recria o diretório de staging
// removido — fechando o use-after-cleanup do drainer global.
func TestChunkAssembler_WriteChunkAfterCleanupRejected(t *testing.T) {
	asm := newBufAssembler(t, "closed-write")
	asm.Cleanup()

	err := asm.WriteChunk(5, bytes.NewReader([]byte("data")), 4)
	if !errors.Is(err, ErrAssemblerClosed) {
		t.Fatalf("expected ErrAssemblerClosed, got %v", err)
	}
	if _, statErr := os.Stat(asm.ChunkDir()); !os.IsNotExist(statErr) {
		t.Errorf("staging dir não deve ser recriado após Cleanup (stat err=%v)", statErr)
	}
}

// TestChunkBuffer_DrainDiscardsClosedAssembler garante que o drainer descarta um
// chunk cujo assembler já foi encerrado, sem marcar a sessão como falhada e
// liberando os bytes reservados.
func TestChunkBuffer_DrainDiscardsClosedAssembler(t *testing.T) {
	cb := NewChunkBuffer(newBufConfig(64*1024*1024, 0.0), newBufTestLogger())
	asm := newBufAssembler(t, "drain-closed")
	asm.Cleanup() // closed

	cb.getSessionCounter(asm).Add(10)
	cb.inFlightBytes.Add(10)
	cb.drainSlot(chunkSlot{globalSeq: 3, data: make([]byte, 10), assembler: asm})

	if err := cb.SessionFailed(asm); err != nil {
		t.Fatalf("drain de assembler closed não deve marcar falha, got %v", err)
	}
	if got := cb.inFlightBytes.Load(); got != 0 {
		t.Errorf("inFlightBytes deveria voltar a 0, got %d", got)
	}
}

// TestChunkBuffer_FlushNotStalledWhenDrainerBusy garante que o Flush de uma sessão
// não aborta por falso stall enquanto o drainer global progride (drenando outra
// sessão) — o bug de fairness do drainer compartilhado.
func TestChunkBuffer_FlushNotStalledWhenDrainerBusy(t *testing.T) {
	old := chunkBufferStallInterval
	chunkBufferStallInterval = 20 * time.Millisecond
	defer func() { chunkBufferStallInterval = old }()

	cb := NewChunkBuffer(newBufConfig(64*1024*1024, 0.0), newBufTestLogger())
	asm := newBufAssembler(t, "flush-busy")
	cb.getSessionCounter(asm).Add(1000) // bytes presos aguardando o drainer

	stop := make(chan struct{})
	go func() { // simula o drainer drenando OUTRA sessão
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				cb.totalDrained.Add(1)
			}
		}
	}()
	go func() { // após algumas janelas, libera esta sessão
		time.Sleep(80 * time.Millisecond)
		cb.getSessionCounter(asm).Add(-1000)
		close(stop)
	}()

	if err := cb.Flush(asm); err != nil {
		t.Fatalf("Flush não deveria abortar enquanto o drainer global progride: %v", err)
	}
}

// TestChunkBuffer_FlushStalledWhenDrainerIdle garante que o Flush ainda aborta
// quando nem a sessão nem o drainer global progridem (I/O realmente travado).
func TestChunkBuffer_FlushStalledWhenDrainerIdle(t *testing.T) {
	old := chunkBufferStallInterval
	chunkBufferStallInterval = 20 * time.Millisecond
	defer func() { chunkBufferStallInterval = old }()

	cb := NewChunkBuffer(newBufConfig(64*1024*1024, 0.0), newBufTestLogger())
	asm := newBufAssembler(t, "flush-idle")
	cb.getSessionCounter(asm).Add(1000) // remaining preso, drainer ocioso

	if err := cb.Flush(asm); err == nil {
		t.Fatal("Flush deveria abortar quando nem a sessão nem o drainer progridem")
	}
}

// TestChunkBuffer_ForgetSessionClearsMaps garante que ForgetSession remove a
// sessão dos três sync.Map (evita crescimento ilimitado ao longo da vida do server).
func TestChunkBuffer_ForgetSessionClearsMaps(t *testing.T) {
	cb := NewChunkBuffer(newBufConfig(64*1024*1024, 0.0), newBufTestLogger())
	asm := newBufAssembler(t, "forget")

	cb.getSessionCounter(asm).Add(5)
	cb.failedSessions.Store(asm, fmt.Errorf("boom"))
	cb.MarkSessionAborted(asm)

	cb.ForgetSession(asm)

	if _, ok := cb.sessionBytes.Load(asm); ok {
		t.Error("sessionBytes não foi limpo")
	}
	if _, ok := cb.failedSessions.Load(asm); ok {
		t.Error("failedSessions não foi limpo")
	}
	if _, ok := cb.abortedSessions.Load(asm); ok {
		t.Error("abortedSessions não foi limpo")
	}
}

// newBufTestLogger retorna um logger silencioso para testes.
func newBufTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// pFloat64 retorna um ponteiro para um valor float64 literal.
// Helper necessário porque config.ChunkBufferConfig.DrainRatio é *float64.
func pFloat64(v float64) *float64 { return &v }

// newBufAssembler cria um ChunkAssembler eager (default) para testes do buffer.
func newBufAssembler(t *testing.T, sessionID string) *ChunkAssembler {
	t.Helper()
	a, err := NewChunkAssembler(sessionID, t.TempDir(), newBufTestLogger())
	if err != nil {
		t.Fatalf("NewChunkAssembler(%s): %v", sessionID, err)
	}
	t.Cleanup(func() { a.Cleanup() })
	return a
}

// newBufConfig cria uma ChunkBufferConfig com SizeRaw e DrainRatioRaw preenchidos.
func newBufConfig(sizeRaw int64, drainRatio float64) config.ChunkBufferConfig {
	return config.ChunkBufferConfig{
		SizeRaw:       sizeRaw,
		DrainRatioRaw: drainRatio,
		DrainRatio:    pFloat64(drainRatio),
	}
}

// --- Desabilitado ---

func TestChunkBuffer_Disabled(t *testing.T) {
	cfg := config.ChunkBufferConfig{Size: "0", SizeRaw: 0}
	if NewChunkBuffer(cfg, newBufTestLogger()) != nil {
		t.Fatal("expected nil ChunkBuffer when size=0")
	}
}

func TestChunkBuffer_Disabled_EmptySize(t *testing.T) {
	if NewChunkBuffer(config.ChunkBufferConfig{}, newBufTestLogger()) != nil {
		t.Fatal("expected nil ChunkBuffer when SizeRaw is 0")
	}
}

func TestChunkBuffer_NilEnabled(t *testing.T) {
	var cb *ChunkBuffer
	if cb.Enabled() {
		t.Fatal("nil ChunkBuffer should not be Enabled()")
	}
}

func TestChunkBuffer_NilStats(t *testing.T) {
	var cb *ChunkBuffer
	if cb.Stats().Enabled {
		t.Fatal("nil ChunkBuffer stats should have Enabled=false")
	}
}

func TestChunkBuffer_NilFlush(t *testing.T) {
	var cb *ChunkBuffer
	if err := cb.Flush(nil); err != nil {
		t.Fatalf("nil ChunkBuffer Flush should be no-op, got: %v", err)
	}
}

// --- Habilitado ---

func TestChunkBuffer_Enabled(t *testing.T) {
	cb := NewChunkBuffer(newBufConfig(64*1024*1024, 0.5), newBufTestLogger())
	if cb == nil || !cb.Enabled() {
		t.Fatal("expected enabled non-nil ChunkBuffer")
	}
	if cb.drainRatio != 0.5 {
		t.Fatalf("expected drainRatio=0.5, got %v", cb.drainRatio)
	}
}

func TestChunkBuffer_CapacityBytes(t *testing.T) {
	cb := NewChunkBuffer(newBufConfig(64*1024*1024, 0.5), newBufTestLogger())
	s := cb.Stats()
	if s.CapacityBytes != 64*1024*1024 {
		t.Errorf("expected CapacityBytes=64MB, got %d", s.CapacityBytes)
	}
}

// --- Push e Drain (write-through, ratio=0.0) ---

func TestChunkBuffer_Push_And_Drain_WriteThrough(t *testing.T) {
	assembler := newBufAssembler(t, "buf-wt")
	cb := NewChunkBuffer(newBufConfig(64*1024*1024, 0.0), newBufTestLogger())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cb.StartDrainer(ctx)

	for i, s := range []string{"HELLO", "WORLD", "!!!!"} {
		if _, err := cb.Push(uint32(i), []byte(s), assembler, nil); err != nil {
			t.Fatalf("Push(%d): %v", i, err)
		}
	}

	if !bufWaitDrained(cb, 3, 2*time.Second) {
		t.Fatalf("not drained: pushed=%d drained=%d", cb.totalPushed.Load(), cb.totalDrained.Load())
	}

	_, totalBytes, err := assembler.Finalize()
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if totalBytes != int64(len("HELLOWORLD!!!!")) {
		t.Errorf("expected %d bytes, got %d", len("HELLOWORLD!!!!"), totalBytes)
	}
}

// --- Push e Drain (ratio=0.5, Flush forçado) ---

func TestChunkBuffer_Push_And_Drain_Ratio(t *testing.T) {
	assembler := newBufAssembler(t, "buf-ratio")
	cb := NewChunkBuffer(newBufConfig(10*1024*1024, 0.5), newBufTestLogger())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cb.StartDrainer(ctx)

	for i := 0; i < 5; i++ {
		if _, err := cb.Push(uint32(i), []byte("AB"), assembler, nil); err != nil {
			t.Fatalf("Push(%d): %v", i, err)
		}
	}
	// Chunks de 2 bytes em 10MB nunca atingem threshold=0.5 por si só.
	// Flush() força o drain — exatamente o que ocorre antes de Finalize() em produção.
	if err := cb.Flush(assembler); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if cb.totalDrained.Load() != 5 {
		t.Errorf("expected 5 drained after Flush, got %d", cb.totalDrained.Load())
	}
}

// --- Fallback: chunk maior que capacidade disponível ---

func TestChunkBuffer_Fallback_ChunkExceedsCapacity(t *testing.T) {
	assembler := newBufAssembler(t, "buf-fallback")
	cb := NewChunkBuffer(newBufConfig(4*1024, 0.5), newBufTestLogger()) // buffer 4KB

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cb.StartDrainer(ctx)

	bigChunk := bytes.Repeat([]byte("X"), 8*1024) // 8KB > 4KB → fallback
	if _, err := cb.Push(0, bigChunk, assembler, nil); err != nil {
		t.Fatalf("Push com fallback não deve retornar erro: %v", err)
	}

	if cb.totalFallbacks.Load() != 1 {
		t.Errorf("expected 1 fallback, got %d", cb.totalFallbacks.Load())
	}
	if cb.totalPushed.Load() != 0 {
		t.Errorf("fallback não deve incrementar totalPushed, got %d", cb.totalPushed.Load())
	}

	_, totalBytes, err := assembler.Finalize()
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if totalBytes != int64(len(bigChunk)) {
		t.Errorf("expected %d bytes after fallback, got %d", len(bigChunk), totalBytes)
	}
}

// --- Stats ---

func TestChunkBuffer_Stats(t *testing.T) {
	assembler := newBufAssembler(t, "buf-stats")
	cb := NewChunkBuffer(newBufConfig(32*1024*1024, 0.5), newBufTestLogger())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cb.StartDrainer(ctx)

	for i := 0; i < 2; i++ {
		if _, err := cb.Push(uint32(i), []byte("TEST"), assembler, nil); err != nil {
			t.Fatalf("Push(%d): %v", i, err)
		}
	}
	if err := cb.Flush(assembler); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	s := cb.Stats()
	if !s.Enabled {
		t.Error("expected Enabled=true")
	}
	if s.TotalPushed != 2 {
		t.Errorf("expected TotalPushed=2, got %d", s.TotalPushed)
	}
	if s.TotalDrained != 2 {
		t.Errorf("expected TotalDrained=2, got %d", s.TotalDrained)
	}
	if s.BackpressureEvents != 0 {
		t.Errorf("expected BackpressureEvents=0, got %d", s.BackpressureEvents)
	}
	if s.DrainRatio != 0.5 {
		t.Errorf("expected DrainRatio=0.5, got %v", s.DrainRatio)
	}
	if s.InFlightBytes != 0 {
		t.Errorf("expected InFlightBytes=0 after flush, got %d", s.InFlightBytes)
	}
}

// --- FillRatio ---

func TestChunkBuffer_FillRatio(t *testing.T) {
	const sizeRaw = 4 * 1024 * 1024 // 4MB
	cb := NewChunkBuffer(newBufConfig(sizeRaw, 1.0), newBufTestLogger())
	// sem drainer — testa apenas o tracking de bytes

	assembler := newBufAssembler(t, "buf-fillratio")
	data := make([]byte, 1*1024*1024) // 1MB → fill = 0.25
	if _, err := cb.Push(0, data, assembler, nil); err != nil {
		t.Fatalf("Push: %v", err)
	}

	s := cb.Stats()
	if s.InFlightBytes != int64(len(data)) {
		t.Errorf("expected InFlightBytes=%d, got %d", len(data), s.InFlightBytes)
	}
	expected := float64(len(data)) / float64(sizeRaw)
	if s.FillRatio < expected-0.01 || s.FillRatio > expected+0.01 {
		t.Errorf("expected FillRatio~%.4f, got %.4f", expected, s.FillRatio)
	}
}

// --- Flush scoped por sessão (FIX #1) ---

func TestChunkBuffer_Flush_WaitsForDrain(t *testing.T) {
	assembler := newBufAssembler(t, "buf-flush")
	cb := NewChunkBuffer(newBufConfig(32*1024*1024, 1.0), newBufTestLogger()) // drain manual

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cb.StartDrainer(ctx)

	for i := 0; i < 3; i++ {
		if _, err := cb.Push(uint32(i), []byte("FLUSH_TEST"), assembler, nil); err != nil {
			t.Fatalf("Push(%d): %v", i, err)
		}
	}
	if err := cb.Flush(assembler); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if cb.inFlightBytes.Load() != 0 {
		t.Errorf("Flush returned but inFlightBytes=%d", cb.inFlightBytes.Load())
	}
}

func TestChunkBuffer_Flush_NoPending_DoesNotCreateSessionEntry(t *testing.T) {
	assembler := newBufAssembler(t, "buf-flush-empty")
	cb := NewChunkBuffer(newBufConfig(32*1024*1024, 1.0), newBufTestLogger())

	if got := countSessionEntries(cb); got != 0 {
		t.Fatalf("expected 0 session entries before Flush, got %d", got)
	}

	if err := cb.Flush(assembler); err != nil {
		t.Fatalf("Flush on empty session should be no-op, got: %v", err)
	}

	if got := countSessionEntries(cb); got != 0 {
		t.Fatalf("expected 0 session entries after empty Flush, got %d", got)
	}
}

func TestChunkBuffer_Flush_ZeroCounter_CleansSessionEntry(t *testing.T) {
	assembler := newBufAssembler(t, "buf-flush-zero")
	cb := NewChunkBuffer(newBufConfig(32*1024*1024, 1.0), newBufTestLogger())

	// Simula uma entrada residual zerada no mapa (cenário de vazamento).
	cb.getSessionCounter(assembler)
	if got := countSessionEntries(cb); got != 1 {
		t.Fatalf("expected 1 session entry before Flush, got %d", got)
	}

	if err := cb.Flush(assembler); err != nil {
		t.Fatalf("Flush should clean zero counter entry, got: %v", err)
	}

	if got := countSessionEntries(cb); got != 0 {
		t.Fatalf("expected 0 session entries after Flush cleanup, got %d", got)
	}
}

// TestChunkBuffer_Flush_NotBlockedByOtherSession verifica FIX #1:
// Flush da sessão A não deve bloquear enquanto a sessão B ainda está enviando chunks.
func TestChunkBuffer_Flush_NotBlockedByOtherSession(t *testing.T) {
	assemblerA := newBufAssembler(t, "buf-session-A")
	assemblerB := newBufAssembler(t, "buf-session-B")
	cb := NewChunkBuffer(newBufConfig(64*1024*1024, 0.0), newBufTestLogger())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cb.StartDrainer(ctx)

	// Envia 3 chunks da sessão A e drena completamente.
	for i := 0; i < 3; i++ {
		if _, err := cb.Push(uint32(i), []byte("SESSION_A"), assemblerA, nil); err != nil {
			t.Fatalf("Push A(%d): %v", i, err)
		}
	}

	// Envia 1 chunk da sessão B sem drenar (simula sessão ainda ativa).
	// O drainer vai processar, mas o teste verifica que Flush(A) não aguarda B.
	if _, err := cb.Push(0, []byte("SESSION_B"), assemblerB, nil); err != nil {
		t.Fatalf("Push B: %v", err)
	}

	// Flush(A) deve retornar rapidamente — não deve esperar bytes da sessão B.
	flushDone := make(chan error, 1)
	go func() { flushDone <- cb.Flush(assemblerA) }()

	select {
	case err := <-flushDone:
		if err != nil {
			t.Errorf("Flush(A) should succeed independently of session B: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Flush(A) bloqueou esperando por sessão B — FIX #1 not working")
	}
}

// --- Race condition: reserva de bytes via CAS (FIX #2) ---

func TestChunkBuffer_CAS_NoRaceOnCapacity(t *testing.T) {
	// Usa o race detector do go test (-race) para detectar acessos concorrentes.
	assembler := newBufAssembler(t, "buf-cas")
	const sizeRaw = 64 * 1024 * 1024
	cb := NewChunkBuffer(newBufConfig(sizeRaw, 0.0), newBufTestLogger())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cb.StartDrainer(ctx)

	const n = 50
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(seq int) {
			defer wg.Done()
			// Cada goroutine tenta fazer push concorrentemente — CAS evita race.
			_, _ = cb.Push(uint32(seq), make([]byte, 512*1024), assembler, nil) // 512KB cada
		}(i)
	}
	wg.Wait()

	if err := cb.Flush(assembler); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	// Invariante: inFlightBytes nunca deve exceder sizeRaw (o CAS evita overflow).
	s := cb.Stats()
	if s.InFlightBytes > sizeRaw {
		t.Errorf("inFlightBytes=%d exceeded sizeRaw=%d: CAS race condition", s.InFlightBytes, sizeRaw)
	}
}

// --- Backpressure ---

func TestChunkBuffer_Backpressure(t *testing.T) {
	cb := NewChunkBuffer(newBufConfig(1*1024*1024, 0.5), newBufTestLogger())
	assembler := newBufAssembler(t, "buf-bp")

	if cap(cb.slots) < 2 {
		t.Skipf("unexpected capacity %d", cap(cb.slots))
	}

	data := make([]byte, 64)
	for i := 0; i < cap(cb.slots); i++ {
		if _, err := cb.Push(uint32(i), data, assembler, nil); err != nil {
			t.Fatalf("Push(%d) deveria funcionar: %v", i, err)
		}
	}

	done := make(chan error, 1)
	go func() {
		_, err := cb.Push(uint32(cap(cb.slots)), data, assembler, nil)
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Error("expected backpressure error when buffer is full")
		}
		if cb.backpressureEvents.Load() != 1 {
			t.Errorf("expected 1 backpressure event, got %d", cb.backpressureEvents.Load())
		}
	case <-time.After(chunkBufferPushTimeout + 2*time.Second):
		t.Fatal("Push did not return after timeout")
	}
}

// --- Concorrência ---

func TestChunkBuffer_ConcurrentPush(t *testing.T) {
	assembler := newBufAssembler(t, "buf-concurrent")
	cb := NewChunkBuffer(newBufConfig(64*1024*1024, 0.0), newBufTestLogger())

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cb.StartDrainer(ctx)

	const n = 20
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(seq int) {
			defer wg.Done()
			if _, err := cb.Push(uint32(seq), []byte("DATA"), assembler, nil); err != nil {
				t.Errorf("Push(%d): %v", seq, err)
			}
		}(i)
	}
	wg.Wait()

	if !bufWaitDrained(cb, n, 3*time.Second) {
		t.Fatalf("not drained: pushed=%d drained=%d",
			cb.totalPushed.Load(), cb.totalDrained.Load())
	}
}

// --- Helpers ---

func bufWaitDrained(cb *ChunkBuffer, n int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cb.totalDrained.Load() >= int64(n) {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func countSessionEntries(cb *ChunkBuffer) int {
	var n int
	cb.sessionBytes.Range(func(_, _ any) bool {
		n++
		return true
	})
	return n
}

// --- SessionBytes ---

func TestChunkBuffer_SessionBytes_Nil(t *testing.T) {
	var cb *ChunkBuffer
	if got := cb.SessionBytes(nil); got != 0 {
		t.Errorf("nil ChunkBuffer.SessionBytes should return 0, got %d", got)
	}
}

func TestChunkBuffer_SessionBytes_NoEntry(t *testing.T) {
	cb := NewChunkBuffer(newBufConfig(32*1024*1024, 1.0), newBufTestLogger())
	assembler := newBufAssembler(t, "sb-noentry")
	// Nenhum push foi feito — SessionBytes deve retornar 0 sem criar entrada.
	if got := cb.SessionBytes(assembler); got != 0 {
		t.Errorf("expected SessionBytes=0 before any push, got %d", got)
	}
	if n := countSessionEntries(cb); n != 0 {
		t.Errorf("SessionBytes should not create session entry, got %d entries", n)
	}
}

func TestChunkBuffer_SessionBytes_AfterPush(t *testing.T) {
	assembler := newBufAssembler(t, "sb-push")
	cb := NewChunkBuffer(newBufConfig(32*1024*1024, 1.0), newBufTestLogger())
	// Sem drainer — chunk fica em voo.
	data := make([]byte, 4096)
	if _, err := cb.Push(0, data, assembler, nil); err != nil {
		t.Fatalf("Push: %v", err)
	}
	got := cb.SessionBytes(assembler)
	if got != int64(len(data)) {
		t.Errorf("expected SessionBytes=%d, got %d", len(data), got)
	}
}

// --- DrainRateMBs ---

func TestChunkBuffer_DrainRateMBs_Nil(t *testing.T) {
	var cb *ChunkBuffer
	s := cb.Stats()
	if s.DrainRateMBs != 0 {
		t.Errorf("nil ChunkBuffer DrainRateMBs should be 0, got %f", s.DrainRateMBs)
	}
}

func TestChunkBuffer_DrainRateMBs_FirstCall(t *testing.T) {
	cb := NewChunkBuffer(newBufConfig(64*1024*1024, 0.0), newBufTestLogger())
	s := cb.Stats()
	// Primeira chamada sempre retorna 0 (snapshot ainda não construído).
	if s.DrainRateMBs != 0 {
		t.Errorf("first Stats() DrainRateMBs should be 0.0 (no snapshot yet), got %f", s.DrainRateMBs)
	}
}

func TestChunkBuffer_DrainRateMBs_AfterDrain(t *testing.T) {
	assembler := newBufAssembler(t, "drainrate")
	cb := NewChunkBuffer(newBufConfig(64*1024*1024, 0.0), newBufTestLogger())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cb.StartDrainer(ctx)

	// Primeira chamada inicializa snapshot.
	cb.Stats()

	for i := 0; i < 5; i++ {
		if _, err := cb.Push(uint32(i), make([]byte, 512*1024), assembler, nil); err != nil {
			t.Fatalf("Push(%d): %v", i, err)
		}
	}
	if !bufWaitDrained(cb, 5, 3*time.Second) {
		t.Fatalf("not drained")
	}

	// Aguarda 1s para que a janela do snapshot se abra.
	time.Sleep(1100 * time.Millisecond)

	s := cb.Stats()
	// Não exigimos valor exato, apenas que a taxa seja >= 0 e tenha sido calculada.
	if s.DrainRateMBs < 0 {
		t.Errorf("DrainRateMBs should be >= 0, got %f", s.DrainRateMBs)
	}
	if s.TotalDrained != 5 {
		t.Errorf("expected 5 drained, got %d", s.TotalDrained)
	}
}

// --- drainSlot failure handling ---

// TestChunkBuffer_DrainSlot_WriteChunkFailure_SessionMarkedFailed é o teste de
// regressão para o bug de produção onde drainSlot engolia erros de WriteChunk
// silenciosamente, descartando chunks e causando "missing chunk seq N in lazy
// assembly" horas depois na finalização.
//
// O fix: drainSlot faz retry 3x com backoff. Em falha permanente, registra a
// sessão como falhada via failedSessions. O handler consulta SessionFailed()
// antes de Finalize() para falhar fast com erro descritivo.
func TestChunkBuffer_DrainSlot_WriteChunkFailure_SessionMarkedFailed(t *testing.T) {
	// Cria assembler lazy com chunkDir em path read-only para forçar falha em writeChunkFile.
	tmpDir := t.TempDir()
	assembler, err := NewChunkAssemblerWithOptions("drain-fail", tmpDir, newBufTestLogger(), ChunkAssemblerOptions{
		Mode:             AssemblerModeLazy,
		PendingMemLimit:  0,
		FsyncChunkWrites: true, // fsync ativo para forçar passagem por writeChunkFile
	})
	if err != nil {
		t.Fatalf("NewChunkAssemblerWithOptions: %v", err)
	}
	t.Cleanup(func() { assembler.Cleanup() })

	// Injeta falha no syncFile para simular I/O error persistente.
	origSync := syncFile
	syncFile = func(f *os.File) error {
		return fmt.Errorf("injected I/O error: disk full")
	}
	t.Cleanup(func() { syncFile = origSync })

	cb := NewChunkBuffer(newBufConfig(64*1024*1024, 0.0), newBufTestLogger())

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cb.StartDrainer(ctx)

	// Antes de qualquer push, sessão deve estar saudável.
	if err := cb.SessionFailed(assembler); err != nil {
		t.Fatalf("SessionFailed should be nil before push, got: %v", err)
	}

	// Push chunk — drainer vai tentar WriteChunk que falhará via syncFile.
	data := []byte("CHUNK_THAT_WILL_FAIL")
	if _, err := cb.Push(0, data, assembler, nil); err != nil {
		t.Fatalf("Push: %v", err)
	}

	// Aguarda o drainer processar (retry 3x com backoff ~100ms+200ms+400ms ≈ 700ms).
	if !bufWaitDrained(cb, 1, 5*time.Second) {
		t.Fatalf("drainer não processou o slot: drained=%d", cb.totalDrained.Load())
	}

	// INVARIANTE CRÍTICO: sessão deve estar marcada como falhada.
	if err := cb.SessionFailed(assembler); err == nil {
		t.Fatal("BUG: SessionFailed retornou nil após WriteChunk falhar — " +
			"chunk descartado silenciosamente, causaria 'missing chunk seq' no Finalize")
	} else {
		t.Logf("OK: SessionFailed retornou erro esperado: %v", err)
	}
}

// TestChunkBuffer_DrainSlot_RetrySuccess verifica que o retry do drainSlot
// funciona: falha na 1ª tentativa (syncFile mockado) e sucede na 2ª.
func TestChunkBuffer_DrainSlot_RetrySuccess(t *testing.T) {
	tmpDir := t.TempDir()
	assembler, err := NewChunkAssemblerWithOptions("drain-retry", tmpDir, newBufTestLogger(), ChunkAssemblerOptions{
		Mode:             AssemblerModeLazy,
		PendingMemLimit:  0,
		FsyncChunkWrites: true,
	})
	if err != nil {
		t.Fatalf("NewChunkAssemblerWithOptions: %v", err)
	}
	t.Cleanup(func() { assembler.Cleanup() })

	// Fail na 1ª chamada, succeed nas subsequentes.
	var callCount int32
	origSync := syncFile
	syncFile = func(f *os.File) error {
		n := atomic.AddInt32(&callCount, 1)
		if n == 1 {
			return fmt.Errorf("transient I/O error")
		}
		return origSync(f)
	}
	t.Cleanup(func() { syncFile = origSync })

	cb := NewChunkBuffer(newBufConfig(64*1024*1024, 0.0), newBufTestLogger())

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cb.StartDrainer(ctx)

	if _, err := cb.Push(0, []byte("RETRY_CHUNK"), assembler, nil); err != nil {
		t.Fatalf("Push: %v", err)
	}

	if !bufWaitDrained(cb, 1, 5*time.Second) {
		t.Fatalf("drainer não processou o slot")
	}

	// Sessão NÃO deve estar falhada — retry foi bem-sucedido.
	if err := cb.SessionFailed(assembler); err != nil {
		t.Fatalf("SessionFailed should be nil after successful retry, got: %v", err)
	}

	// O chunk deve estar no assembler (pendingChunks).
	assembler.mu.Lock()
	_, exists := assembler.pendingChunks[0]
	assembler.mu.Unlock()
	if !exists {
		t.Fatal("chunk seq 0 deveria existir no assembler após retry bem-sucedido")
	}
}

// TestChunkBuffer_SessionFailed_NilBuffer verifica que SessionFailed é no-op em buffer nil.
func TestChunkBuffer_SessionFailed_NilBuffer(t *testing.T) {
	var cb *ChunkBuffer
	if err := cb.SessionFailed(nil); err != nil {
		t.Fatalf("nil ChunkBuffer SessionFailed should return nil, got: %v", err)
	}
}

// TestChunkBuffer_SessionFailed_HealthySession verifica que SessionFailed retorna nil
// quando a sessão está saudável (sem falhas de drain).
func TestChunkBuffer_SessionFailed_HealthySession(t *testing.T) {
	assembler := newBufAssembler(t, "healthy")
	cb := NewChunkBuffer(newBufConfig(64*1024*1024, 0.0), newBufTestLogger())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cb.StartDrainer(ctx)

	if _, err := cb.Push(0, []byte("OK"), assembler, nil); err != nil {
		t.Fatalf("Push: %v", err)
	}
	if err := cb.Flush(assembler); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	if err := cb.SessionFailed(assembler); err != nil {
		t.Fatalf("SessionFailed should be nil for healthy session, got: %v", err)
	}
}

// --- MarkSessionAborted ---

// TestChunkBuffer_DrainSlot_SkipsAbortedSession verifica que chunks de sessões
// abortadas são descartados no drain sem tentar WriteChunk, evitando
// cascade de I/O errors em diretórios já removidos.
func TestChunkBuffer_DrainSlot_SkipsAbortedSession(t *testing.T) {
	assembler := newBufAssembler(t, "aborted-session")
	cb := NewChunkBuffer(newBufConfig(64*1024*1024, 0.0), newBufTestLogger())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cb.StartDrainer(ctx)

	// Push chunk antes do abort.
	if _, err := cb.Push(0, []byte("WILL_BE_ABORTED"), assembler, nil); err != nil {
		t.Fatalf("Push: %v", err)
	}

	// Marca sessão como abortada ANTES do drain completar.
	cb.MarkSessionAborted(assembler)

	// Aguarda o drain processar o slot (deve descartar silenciosamente).
	if !bufWaitDrained(cb, 1, 3*time.Second) {
		t.Fatalf("slot not drained after abort: drained=%d", cb.totalDrained.Load())
	}

	// INVARIANTE: inFlightBytes deve ser 0 após descarte.
	if got := cb.inFlightBytes.Load(); got != 0 {
		t.Errorf("expected inFlightBytes=0 after abort drain, got %d", got)
	}

	// Sessão NÃO deve estar marcada como falhada — foi descartada, não falhou.
	if err := cb.SessionFailed(assembler); err != nil {
		t.Errorf("SessionFailed should be nil after abort discard, got: %v", err)
	}
}

// TestChunkBuffer_MarkSessionAborted_NilSafe verifica que MarkSessionAborted
// é no-op seguro em ChunkBuffer nil e com assembler nil.
func TestChunkBuffer_MarkSessionAborted_NilSafe(t *testing.T) {
	var cb *ChunkBuffer
	cb.MarkSessionAborted(nil) // não deve panic

	cb2 := NewChunkBuffer(newBufConfig(64*1024*1024, 0.0), newBufTestLogger())
	cb2.MarkSessionAborted(nil) // não deve panic
}

// --- Stall Detector ---

// TestChunkBuffer_Flush_StallDetected verifica que o flush falha rapidamente
// quando nenhum progresso é feito (I/O travado).
func TestChunkBuffer_Flush_StallDetected(t *testing.T) {
	// Override temporais para teste rápido.
	origStall := chunkBufferStallInterval
	origMax := chunkBufferMaxFlushTimeout
	chunkBufferStallInterval = 200 * time.Millisecond
	chunkBufferMaxFlushTimeout = 5 * time.Second
	t.Cleanup(func() {
		chunkBufferStallInterval = origStall
		chunkBufferMaxFlushTimeout = origMax
	})

	assembler := newBufAssembler(t, "stall-detect")
	cb := NewChunkBuffer(newBufConfig(32*1024*1024, 1.0), newBufTestLogger())
	// Sem drainer — chunks ficam no canal, counter nunca diminui.
	// Push no canal diretamente.
	data := []byte("STALL_DATA")
	if _, err := cb.Push(0, data, assembler, nil); err != nil {
		t.Fatalf("Push: %v", err)
	}

	// Flush deve detectar stall e retornar erro após ~200ms.
	start := time.Now()
	err := cb.Flush(assembler)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected stall error from Flush, got nil")
	}
	if elapsed > 2*time.Second {
		t.Errorf("stall detection took too long: %s (expected ~200ms)", elapsed)
	}
	t.Logf("stall detected in %s: %v", elapsed, err)
}

// TestChunkBuffer_Flush_SlowProgress_Succeeds verifica que o flush aguarda
// enquanto houver progresso, mesmo que lento.
func TestChunkBuffer_Flush_SlowProgress_Succeeds(t *testing.T) {
	origStall := chunkBufferStallInterval
	origMax := chunkBufferMaxFlushTimeout
	chunkBufferStallInterval = 300 * time.Millisecond
	chunkBufferMaxFlushTimeout = 5 * time.Second
	t.Cleanup(func() {
		chunkBufferStallInterval = origStall
		chunkBufferMaxFlushTimeout = origMax
	})

	assembler := newBufAssembler(t, "slow-progress")
	cb := NewChunkBuffer(newBufConfig(32*1024*1024, 1.0), newBufTestLogger())
	// Drainer com atraso: inicia após 100ms para simular I/O lento.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Push 3 chunks.
	for i := 0; i < 3; i++ {
		if _, err := cb.Push(uint32(i), []byte("SLOW"), assembler, nil); err != nil {
			t.Fatalf("Push(%d): %v", i, err)
		}
	}

	// Inicia drainer com delay — progresso lento.
	go func() {
		time.Sleep(100 * time.Millisecond)
		cb.StartDrainer(ctx)
	}()

	// Flush deve aguardar e retornar sucesso com progresso.
	err := cb.Flush(assembler)
	if err != nil {
		t.Fatalf("expected Flush to succeed with slow progress, got: %v", err)
	}
}

// TestChunkBuffer_Flush_MaxTimeout_EnforcesLimit verifica o safety net:
// mesmo com progresso contínuo, o flush falha após chunkBufferMaxFlushTimeout.
func TestChunkBuffer_Flush_MaxTimeout_EnforcesLimit(t *testing.T) {
	origStall := chunkBufferStallInterval
	origMax := chunkBufferMaxFlushTimeout
	chunkBufferStallInterval = 100 * time.Millisecond
	chunkBufferMaxFlushTimeout = 400 * time.Millisecond
	t.Cleanup(func() {
		chunkBufferStallInterval = origStall
		chunkBufferMaxFlushTimeout = origMax
	})

	assembler := newBufAssembler(t, "max-timeout")
	cb := NewChunkBuffer(newBufConfig(32*1024*1024, 1.0), newBufTestLogger())

	// Simula progresso infinito: continuamente adiciona bytes ao counter
	// para evitar stall detection, mas nunca chega a zero.
	counter := cb.getSessionCounter(assembler)
	counter.Store(1000000) // 1MB fake em voo

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Goroutine que faz "progresso falso" — diminui bytes mas nunca zera.
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			default:
				// Decrementa um pouco a cada tick para simular progresso.
				if counter.Load() > 100 {
					counter.Add(-10)
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
	}()

	start := time.Now()
	err := cb.Flush(assembler)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected max timeout error from Flush, got nil")
	}
	if elapsed < 350*time.Millisecond || elapsed > 2*time.Second {
		t.Errorf("max timeout took unexpected time: %s (expected ~400ms)", elapsed)
	}
	t.Logf("max timeout enforced in %s: %v", elapsed, err)
}

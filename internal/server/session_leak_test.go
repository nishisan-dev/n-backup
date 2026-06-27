// Copyright (c) 2025 Nishisan. All rights reserved.
// Use of this source code is governed by the N-Backup License (Non-Commercial Evaluation)
// that can be found in the LICENSE file.

package server

import (
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/nishisan-dev/n-backup/internal/config"
)

// TestFailParallelSession_RemovesSession garante que failParallelSession marca a
// fase como failed e remove a sessão do registro — sem isso, um finalize abortado
// vazaria a sessão (CleanupExpiredSessions nunca reapa fases pós-ingestão ativas).
func TestFailParallelSession_RemovesSession(t *testing.T) {
	dir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	assembler, err := NewChunkAssembler("fail-test", dir, logger)
	if err != nil {
		t.Fatalf("NewChunkAssembler: %v", err)
	}
	sessions := &sync.Map{}
	h := &Handler{sessions: sessions, cfg: &config.ServerConfig{}}

	ps := &ParallelSession{
		SessionID:   "fail-test",
		Assembler:   assembler,
		AgentName:   "a",
		StorageName: "s",
		BackupName:  "b",
		Phase:       NewSessionPhaseTracker(),
	}
	ps.Phase.Set(PhaseAssembling)
	sessions.Store("fail-test", ps)

	h.failParallelSession(ps, "finalize_error", time.Now(), 0)

	if _, ok := sessions.Load("fail-test"); ok {
		t.Fatal("session should be removed from registry after failParallelSession")
	}
	if got := ps.Phase.Get(); got != PhaseFailed {
		t.Fatalf("phase = %q, want %q", got, PhaseFailed)
	}
}

// TestHandler_SnapshotStreamTickBytes garante que o snapshot por intervalo move
// TrafficIn → TickBytes e zera TrafficIn, de modo que o throughput por stream
// reflete o intervalo (e não um contador acumulado), mesmo sem FlowRotation.
func TestHandler_SnapshotStreamTickBytes(t *testing.T) {
	sessions := &sync.Map{}
	h := &Handler{sessions: sessions, cfg: &config.ServerConfig{}}
	ps := &ParallelSession{Slots: PreallocateSlots(2)}
	ps.Slots[0].TrafficIn.Store(1000)
	ps.Slots[1].TrafficIn.Store(2000)
	sessions.Store("s", ps)

	h.snapshotStreamTickBytes()

	if got := ps.Slots[0].TickBytes.Load(); got != 1000 {
		t.Errorf("slot0 TickBytes=%d, want 1000", got)
	}
	if got := ps.Slots[0].TrafficIn.Load(); got != 0 {
		t.Errorf("slot0 TrafficIn should reset to 0, got %d", got)
	}

	// Intervalo seguinte sem tráfego → TickBytes zera (não acumula).
	h.snapshotStreamTickBytes()
	if got := ps.Slots[0].TickBytes.Load(); got != 0 {
		t.Errorf("slot0 TickBytes should be 0 after idle interval, got %d", got)
	}
}

// TestCleanupExpiredSessions_ReapsStuckPostIngestion garante a defesa em
// profundidade: uma sessão pós-ingestão ativa dentro de 4×ttl é mantida, mas uma
// estagnada além de 4×ttl (handler travado) é reapada em vez de vazar.
func TestCleanupExpiredSessions_ReapsStuckPostIngestion(t *testing.T) {
	dir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	sessions := &sync.Map{}
	h := &Handler{sessions: sessions, cfg: &config.ServerConfig{}}

	mkSession := func(id string, idle time.Duration, phase string) {
		asm, err := NewChunkAssembler(id, dir, logger)
		if err != nil {
			t.Fatalf("NewChunkAssembler: %v", err)
		}
		ps := &ParallelSession{
			SessionID:   id,
			Assembler:   asm,
			AgentName:   "a",
			StorageName: "s",
			BackupName:  "b",
			MaxStreams:  1,
			Done:        make(chan struct{}),
			CreatedAt:   time.Now().Add(-idle),
			Phase:       NewSessionPhaseTracker(),
		}
		ps.Phase.Set(phase)
		ps.LastActivity.Store(time.Now().Add(-idle).UnixNano())
		sessions.Store(id, ps)
	}

	ttl := time.Hour
	mkSession("active-assembling", 2*time.Hour, PhaseAssembling) // < 4×ttl → mantida
	mkSession("stuck-assembling", 5*time.Hour, PhaseAssembling)  // > 4×ttl → reapada

	h.CleanupExpiredSessions(ttl, logger)

	if _, ok := sessions.Load("active-assembling"); !ok {
		t.Error("active post-ingestion session within 4×ttl should be kept")
	}
	if _, ok := sessions.Load("stuck-assembling"); ok {
		t.Error("stuck post-ingestion session beyond 4×ttl should be reaped")
	}
}

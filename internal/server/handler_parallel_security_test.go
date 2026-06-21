// Copyright (c) 2025 Nishisan. All rights reserved.
// Use of this source code is governed by the N-Backup License (Non-Commercial Evaluation)
// that can be found in the LICENSE file.

package server

import (
	"context"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/nishisan-dev/n-backup/internal/config"
	"github.com/nishisan-dev/n-backup/internal/protocol"
)

func TestReceiveParallelStreamRejectsOversizedChunkBeforeAllocation(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := NewHandler(&config.ServerConfig{}, logger, &sync.Map{}, &sync.Map{})
	session := &ParallelSession{
		AgentName: "agent-a",
		ChunkSize: minParallelChunkSize,
		Slots:     PreallocateSlots(1),
	}
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()

	writeDone := make(chan error, 1)
	go func() {
		writeDone <- protocol.WriteChunkHeader(clientConn, 0, maxParallelChunkSize+1, 0, 0)
	}()

	_, err := h.receiveParallelStream(context.Background(), serverConn, serverConn, serverConn, 0, session, logger)
	if err == nil || !strings.Contains(err.Error(), "invalid chunk length") {
		t.Fatalf("expected invalid length error before payload allocation, got %v", err)
	}
	if err := <-writeDone; err != nil {
		t.Fatalf("writing header: %v", err)
	}
}

func TestReceiveParallelStreamRejectsMismatchedSlotID(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := NewHandler(&config.ServerConfig{}, logger, &sync.Map{}, &sync.Map{})
	session := &ParallelSession{
		AgentName: "agent-a",
		ChunkSize: minParallelChunkSize,
		Slots:     PreallocateSlots(1),
	}
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()

	writeDone := make(chan error, 1)
	go func() {
		writeDone <- protocol.WriteChunkHeader(clientConn, 0, minParallelChunkSize, 1, 0)
	}()

	_, err := h.receiveParallelStream(context.Background(), serverConn, serverConn, serverConn, 0, session, logger)
	if err == nil || !strings.Contains(err.Error(), "claims slot") {
		t.Fatalf("expected slot mismatch error, got %v", err)
	}
	if err := <-writeDone; err != nil {
		t.Fatalf("writing header: %v", err)
	}
}

func TestParallelSessionRejectsJoinAfterFinalizationBegins(t *testing.T) {
	ps := &ParallelSession{}
	if !ps.registerStream() {
		t.Fatal("new session should accept its first stream")
	}
	ps.StreamWg.Done()

	ps.beginFinalization()
	if ps.registerStream() {
		t.Fatal("session must reject a stream after finalization begins")
	}
	ps.StreamWg.Wait()
}

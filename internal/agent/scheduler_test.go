// Copyright (c) 2025 Nishisan. All rights reserved.
// Use of this source code is governed by the N-Backup License (Non-Commercial Evaluation)
// that can be found in the LICENSE file.

package agent

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/nishisan-dev/n-backup/internal/config"
	"github.com/robfig/cron/v3"
)

// TestScheduler_JobNameForEntry garante que o nome do job é resolvido pelo
// EntryID do cron (e não pela posição em cron.Entries(), que é ordenado por
// próxima ativação), corrigindo o next_scheduled_name reportado errado.
func TestScheduler_JobNameForEntry(t *testing.T) {
	s := &Scheduler{
		jobs: []*BackupJob{
			{Entry: config.BackupEntry{Name: "alpha"}, EntryID: cron.EntryID(1)},
			{Entry: config.BackupEntry{Name: "beta"}, EntryID: cron.EntryID(2)},
		},
	}
	if got := s.jobNameForEntry(cron.EntryID(2)); got != "beta" {
		t.Errorf("jobNameForEntry(2) = %q, want beta", got)
	}
	if got := s.jobNameForEntry(cron.EntryID(1)); got != "alpha" {
		t.Errorf("jobNameForEntry(1) = %q, want alpha", got)
	}
	if got := s.jobNameForEntry(cron.EntryID(99)); got != "" {
		t.Errorf("jobNameForEntry(99) = %q, want empty", got)
	}
}

// TestExecuteJob_PreservesHandshakeRTT garante que o HandshakeRTT registrado por
// RunBackup durante a execução não é descartado ao reescrever LastResult.
func TestExecuteJob_PreservesHandshakeRTT(t *testing.T) {
	s := &Scheduler{
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		cfg:    &config.AgentConfig{},
	}
	job := &BackupJob{Entry: config.BackupEntry{Name: "x"}}

	runFn := func(_ context.Context, _ *config.AgentConfig, _ config.BackupEntry, _ *slog.Logger, j *BackupJob) error {
		j.mu.Lock()
		j.LastResult = &BackupJobResult{HandshakeRTT: 42 * time.Millisecond}
		j.mu.Unlock()
		return nil
	}

	s.executeJob(job, job.Entry, runFn)

	if job.LastResult == nil {
		t.Fatal("LastResult nil")
	}
	if job.LastResult.HandshakeRTT != 42*time.Millisecond {
		t.Errorf("HandshakeRTT not preserved: got %v", job.LastResult.HandshakeRTT)
	}
	if job.LastResult.Status != "completed" {
		t.Errorf("status = %q, want completed", job.LastResult.Status)
	}
}

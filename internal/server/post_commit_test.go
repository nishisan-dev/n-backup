// Copyright (c) 2025 Nishisan. All rights reserved.
// Use of this source code is governed by the N-Backup License (Non-Commercial Evaluation)
// that can be found in the LICENSE file.

package server

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/nishisan-dev/n-backup/internal/config"
	"github.com/nishisan-dev/n-backup/internal/objstore"
)

func newTestOrchestrator(t *testing.T, buckets []config.BucketConfig, backends map[string]*objstore.MockBackend) *PostCommitOrchestrator {
	t.Helper()
	factory := func(cfg config.BucketConfig) (objstore.Backend, error) {
		b, ok := backends[cfg.Name]
		if !ok {
			return nil, fmt.Errorf("no mock backend for %q", cfg.Name)
		}
		return b, nil
	}
	o, err := NewPostCommitOrchestrator(buckets, factory, slog.Default())
	if err != nil {
		t.Fatalf("NewPostCommitOrchestrator: %v", err)
	}
	return o
}

// setupAgentBackup cria baseDir/<agent>/<backup> e retorna (baseDir, agentDir),
// reproduzindo o layout real de um storage (AtomicWriter usa baseDir/agent/backup).
func setupAgentBackup(t *testing.T, agent, backup string) (baseDir, agentDir string) {
	t.Helper()
	baseDir = t.TempDir()
	agentDir = filepath.Join(baseDir, agent, backup)
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	return baseDir, agentDir
}

func TestPostCommit_SyncMode(t *testing.T) {
	mock := objstore.NewMockBackend()
	mock.Seed("scripts/web-01/daily/old-backup-1.tar.gz", "scripts/web-01/daily/old-backup-2.tar.gz")

	buckets := []config.BucketConfig{{
		Name:     "s3-mirror",
		Provider: "s3",
		Bucket:   "test-bucket",
		Prefix:   "scripts/",
		Mode:     config.BucketModeSync,
	}}

	backends := map[string]*objstore.MockBackend{"s3-mirror": mock}
	o := newTestOrchestrator(t, buckets, backends)

	baseDir, agentDir := setupAgentBackup(t, "web-01", "daily")
	backupFile := filepath.Join(agentDir, "2026-01-01T00-00-00-000.tar.gz")
	if err := os.WriteFile(backupFile, []byte("backup data"), 0o644); err != nil {
		t.Fatal(err)
	}

	rotated := []string{"old-backup-2.tar.gz"}

	results := o.Execute(context.Background(), backupFile, rotated, baseDir, agentDir)
	if len(results) != 1 || !results[0].Success {
		t.Fatalf("sync should succeed: %+v", results)
	}

	// Upload com a chave hierárquica (agent/backup), não o basename achatado.
	wantUpload := "scripts/web-01/daily/2026-01-01T00-00-00-000.tar.gz"
	if len(mock.UploadCalls) != 1 || mock.UploadCalls[0] != wantUpload {
		t.Errorf("expected upload of %q, got %v", wantUpload, mock.UploadCalls)
	}

	wantDelete := "scripts/web-01/daily/old-backup-2.tar.gz"
	if len(mock.DeleteCalls) != 1 || mock.DeleteCalls[0] != wantDelete {
		t.Errorf("expected delete of %q, got %v", wantDelete, mock.DeleteCalls)
	}

	if _, err := os.Stat(backupFile); err != nil {
		t.Errorf("local file should still exist: %v", err)
	}
}

// TestPostCommit_SyncMode_NoCrossAgentCollision garante que dois agentes com o
// mesmo timestamp de backup produzem chaves remotas distintas (a hierarquia
// agent/backup evita a colisão que sobrescrevia dados no bucket).
func TestPostCommit_SyncMode_NoCrossAgentCollision(t *testing.T) {
	mock := objstore.NewMockBackend()
	buckets := []config.BucketConfig{{
		Name: "s3-mirror", Provider: "s3", Bucket: "b", Prefix: "scripts/", Mode: config.BucketModeSync,
	}}
	o := newTestOrchestrator(t, buckets, map[string]*objstore.MockBackend{"s3-mirror": mock})

	ts := "2026-01-01T00-00-00-000.tar.gz"
	for _, agent := range []string{"web-01", "web-02"} {
		baseDir, agentDir := setupAgentBackup(t, agent, "daily")
		f := filepath.Join(agentDir, ts)
		if err := os.WriteFile(f, []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
		if r := o.Execute(context.Background(), f, nil, baseDir, agentDir); !r[0].Success {
			t.Fatalf("agent %s sync failed: %v", agent, r[0].Error)
		}
	}

	keys := mock.ObjectKeys()
	if len(keys) != 2 {
		t.Fatalf("expected 2 distinct keys (no collision), got %d: %v", len(keys), keys)
	}
}

func TestPostCommit_OffloadMode(t *testing.T) {
	mock := objstore.NewMockBackend()
	buckets := []config.BucketConfig{{
		Name: "offload-nas", Provider: "s3", Bucket: "primary-backups",
		Prefix: "scripts/", Mode: config.BucketModeOffload, Retain: 3,
	}}
	o := newTestOrchestrator(t, buckets, map[string]*objstore.MockBackend{"offload-nas": mock})

	baseDir, agentDir := setupAgentBackup(t, "web-01", "daily")
	backupFile := filepath.Join(agentDir, "2026-01-01T00-00-00-000.tar.gz")
	if err := os.WriteFile(backupFile, []byte("backup data"), 0o644); err != nil {
		t.Fatal(err)
	}

	results := o.Execute(context.Background(), backupFile, nil, baseDir, agentDir)
	if len(results) != 1 || !results[0].Success {
		t.Fatalf("offload should succeed: %+v", results)
	}
	if len(mock.UploadCalls) != 1 {
		t.Fatalf("expected 1 upload call, got %d", len(mock.UploadCalls))
	}
	if _, err := os.Stat(backupFile); !os.IsNotExist(err) {
		t.Error("local file should have been removed by offload")
	}
}

func TestPostCommit_OffloadMode_UploadFailPreservesLocal(t *testing.T) {
	mock := objstore.NewMockBackend()
	mock.UploadErr = fmt.Errorf("simulated upload failure")

	buckets := []config.BucketConfig{{
		Name: "offload-fail", Provider: "s3", Bucket: "primary-backups",
		Prefix: "scripts/", Mode: config.BucketModeOffload, Retain: 3,
	}}
	o := newTestOrchestrator(t, buckets, map[string]*objstore.MockBackend{"offload-fail": mock})
	o.maxRetry = 1

	baseDir, agentDir := setupAgentBackup(t, "web-01", "daily")
	backupFile := filepath.Join(agentDir, "2026-01-01T00-00-00-000.tar.gz")
	if err := os.WriteFile(backupFile, []byte("backup data"), 0o644); err != nil {
		t.Fatal(err)
	}

	results := o.Execute(context.Background(), backupFile, nil, baseDir, agentDir)
	if results[0].Success {
		t.Fatal("offload with upload error should fail")
	}
	if _, err := os.Stat(backupFile); err != nil {
		t.Errorf("local file must survive when upload fails: %v", err)
	}
}

func TestPostCommit_ArchiveMode(t *testing.T) {
	mock := objstore.NewMockBackend()
	buckets := []config.BucketConfig{{
		Name: "cold-archive", Provider: "s3", Bucket: "cold-backups",
		Prefix: "scripts/", Mode: config.BucketModeArchive, Retain: 5,
	}}
	o := newTestOrchestrator(t, buckets, map[string]*objstore.MockBackend{"cold-archive": mock})

	baseDir, agentDir := setupAgentBackup(t, "web-01", "daily")
	for _, name := range []string{"old-1.tar.gz", "old-2.tar.gz"} {
		if err := os.WriteFile(filepath.Join(agentDir, name), []byte("old backup"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	rotated := []string{"old-1.tar.gz", "old-2.tar.gz"}
	results := o.Execute(context.Background(), "", rotated, baseDir, agentDir)
	if len(results) != 1 || !results[0].Success {
		t.Fatalf("archive should succeed: %+v", results)
	}
	if len(mock.UploadCalls) != 2 {
		t.Fatalf("expected 2 upload calls, got %d: %v", len(mock.UploadCalls), mock.UploadCalls)
	}
	// As chaves devem ser hierárquicas.
	want := "scripts/web-01/daily/old-1.tar.gz"
	if mock.UploadCalls[0] != want {
		t.Errorf("expected archive key %q, got %q", want, mock.UploadCalls[0])
	}
}

func TestPostCommit_OffloadRetainRotatesBucket(t *testing.T) {
	mock := objstore.NewMockBackend()
	mock.Seed(
		"scripts/web-01/daily/2026-01-01.tar.gz",
		"scripts/web-01/daily/2026-01-02.tar.gz",
		"scripts/web-01/daily/2026-01-03.tar.gz",
		"scripts/web-01/daily/2026-01-04.tar.gz",
	)

	buckets := []config.BucketConfig{{
		Name: "offload-rotate", Provider: "s3", Bucket: "test-bucket",
		Prefix: "scripts/", Mode: config.BucketModeOffload, Retain: 3,
	}}
	o := newTestOrchestrator(t, buckets, map[string]*objstore.MockBackend{"offload-rotate": mock})

	baseDir, agentDir := setupAgentBackup(t, "web-01", "daily")
	backupFile := filepath.Join(agentDir, "2026-01-05.tar.gz")
	if err := os.WriteFile(backupFile, []byte("new backup"), 0o644); err != nil {
		t.Fatal(err)
	}

	results := o.Execute(context.Background(), backupFile, nil, baseDir, agentDir)
	if !results[0].Success {
		t.Fatalf("offload should succeed: %v", results[0].Error)
	}

	keys := mock.ObjectKeys()
	if len(keys) != 3 {
		t.Fatalf("expected 3 objects after rotation, got %d: %v", len(keys), keys)
	}
}

// TestPostCommit_RotationScopedToAgentBackup garante que a rotação por retain é
// escopada ao agent/backup corrente e NÃO apaga objetos de outro agente sob o
// mesmo prefixo (em offload isso seria perda permanente de dados).
func TestPostCommit_RotationScopedToAgentBackup(t *testing.T) {
	mock := objstore.NewMockBackend()
	// Agente A já tem 3 backups; agente B tem 1 (não deve ser tocado).
	mock.Seed(
		"scripts/web-01/daily/2026-01-01.tar.gz",
		"scripts/web-01/daily/2026-01-02.tar.gz",
		"scripts/web-01/daily/2026-01-03.tar.gz",
		"scripts/web-02/daily/2026-01-01.tar.gz",
	)

	buckets := []config.BucketConfig{{
		Name: "offload-scope", Provider: "s3", Bucket: "test-bucket",
		Prefix: "scripts/", Mode: config.BucketModeOffload, Retain: 2,
	}}
	o := newTestOrchestrator(t, buckets, map[string]*objstore.MockBackend{"offload-scope": mock})

	baseDir, agentDir := setupAgentBackup(t, "web-01", "daily")
	backupFile := filepath.Join(agentDir, "2026-01-04.tar.gz")
	if err := os.WriteFile(backupFile, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}

	if r := o.Execute(context.Background(), backupFile, nil, baseDir, agentDir); !r[0].Success {
		t.Fatalf("offload should succeed: %v", r[0].Error)
	}

	keys := mock.ObjectKeys()
	// web-01: 4 → retain 2 → 2 mantidos. web-02: intacto (1).
	hasOther := false
	web01 := 0
	for _, k := range keys {
		if k == "scripts/web-02/daily/2026-01-01.tar.gz" {
			hasOther = true
		}
		if filepath.Dir(k) == "scripts/web-01/daily" {
			web01++
		}
	}
	if !hasOther {
		t.Error("rotação NÃO deveria apagar o backup de outro agente (web-02)")
	}
	if web01 != 2 {
		t.Errorf("esperado 2 backups de web-01 após retain=2, got %d (%v)", web01, keys)
	}
}

func TestPostCommit_MultipleBucketsParallel(t *testing.T) {
	syncMock := objstore.NewMockBackend()
	archiveMock := objstore.NewMockBackend()

	buckets := []config.BucketConfig{
		{Name: "sync-main", Provider: "s3", Bucket: "b1", Prefix: "p/", Mode: config.BucketModeSync},
		{Name: "archive-cold", Provider: "s3", Bucket: "b2", Prefix: "p/", Mode: config.BucketModeArchive, Retain: 10},
	}
	backends := map[string]*objstore.MockBackend{"sync-main": syncMock, "archive-cold": archiveMock}
	o := newTestOrchestrator(t, buckets, backends)

	baseDir, agentDir := setupAgentBackup(t, "web-01", "daily")
	backupFile := filepath.Join(agentDir, "backup.tar.gz")
	if err := os.WriteFile(backupFile, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	rotated := []string{"old.tar.gz"}
	os.WriteFile(filepath.Join(agentDir, "old.tar.gz"), []byte("old"), 0o644)

	results := o.Execute(context.Background(), backupFile, rotated, baseDir, agentDir)
	if len(results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(results))
	}
	for _, r := range results {
		if !r.Success {
			t.Errorf("bucket %q failed: %v", r.BucketName, r.Error)
		}
	}
	if len(syncMock.UploadCalls) != 1 {
		t.Errorf("sync: expected 1 upload, got %d", len(syncMock.UploadCalls))
	}
	if len(archiveMock.UploadCalls) != 1 {
		t.Errorf("archive: expected 1 upload, got %d", len(archiveMock.UploadCalls))
	}
}

func TestPostCommit_Nil(t *testing.T) {
	var o *PostCommitOrchestrator
	results := o.Execute(context.Background(), "/fake/path", nil, "/fake", "/fake")
	if results != nil {
		t.Errorf("nil orchestrator should return nil results, got %v", results)
	}
	if o.HasBlockingBuckets() {
		t.Error("nil orchestrator should not have blocking buckets")
	}
}

func TestPostCommit_NoBuckets(t *testing.T) {
	o, err := NewPostCommitOrchestrator(nil, nil, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if o != nil {
		t.Error("expected nil orchestrator for empty buckets")
	}
}

func TestPostCommit_SyncMode_SpaceEfficient(t *testing.T) {
	mock := objstore.NewMockBackend()
	mock.Seed("scripts/web-01/daily/old-backup-1.tar.gz", "scripts/web-01/daily/old-backup-2.tar.gz")

	buckets := []config.BucketConfig{{
		Name: "s3-space", Provider: "s3", Bucket: "test-bucket",
		Prefix: "scripts/", Mode: config.BucketModeSync, SyncStrategy: config.SyncStrategySpaceEfficient,
	}}
	o := newTestOrchestrator(t, buckets, map[string]*objstore.MockBackend{"s3-space": mock})

	baseDir, agentDir := setupAgentBackup(t, "web-01", "daily")
	backupFile := filepath.Join(agentDir, "2026-01-01T00-00-00-000.tar.gz")
	if err := os.WriteFile(backupFile, []byte("backup data"), 0o644); err != nil {
		t.Fatal(err)
	}

	rotated := []string{"old-backup-2.tar.gz"}
	results := o.Execute(context.Background(), backupFile, rotated, baseDir, agentDir)
	if len(results) != 1 || !results[0].Success {
		t.Fatalf("sync should succeed: %+v", results)
	}

	wantDelete := "scripts/web-01/daily/old-backup-2.tar.gz"
	if len(mock.DeleteCalls) != 1 || mock.DeleteCalls[0] != wantDelete {
		t.Errorf("expected delete of %q, got %v", wantDelete, mock.DeleteCalls)
	}
	wantUpload := "scripts/web-01/daily/2026-01-01T00-00-00-000.tar.gz"
	if len(mock.UploadCalls) != 1 || mock.UploadCalls[0] != wantUpload {
		t.Errorf("expected upload of %q, got %v", wantUpload, mock.UploadCalls)
	}
	if _, err := os.Stat(backupFile); err != nil {
		t.Errorf("local file should still exist: %v", err)
	}
}

func TestShouldAsyncUpload(t *testing.T) {
	tests := []struct {
		name     string
		buckets  []config.BucketConfig
		expected bool
	}{
		{name: "no buckets", buckets: nil, expected: false},
		{name: "only archive buckets", buckets: []config.BucketConfig{{Mode: config.BucketModeArchive, AsyncUpload: true}}, expected: false},
		{name: "sync with async_upload true", buckets: []config.BucketConfig{{Mode: config.BucketModeSync, AsyncUpload: true}}, expected: true},
		{name: "sync without async_upload", buckets: []config.BucketConfig{{Mode: config.BucketModeSync, AsyncUpload: false}}, expected: false},
		{name: "mixed sync async and sync non-async", buckets: []config.BucketConfig{{Mode: config.BucketModeSync, AsyncUpload: true}, {Mode: config.BucketModeSync, AsyncUpload: false}}, expected: false},
		{name: "sync async + archive async", buckets: []config.BucketConfig{{Mode: config.BucketModeSync, AsyncUpload: true}, {Mode: config.BucketModeArchive, AsyncUpload: true}}, expected: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldAsyncUpload(tt.buckets); got != tt.expected {
				t.Errorf("shouldAsyncUpload() = %v, want %v", got, tt.expected)
			}
		})
	}
}

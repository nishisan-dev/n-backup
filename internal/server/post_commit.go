// Copyright (c) 2025 Nishisan. All rights reserved.
// Use of this source code is governed by the N-Backup License (Non-Commercial Evaluation)
// that can be found in the LICENSE file.

// post_commit.go orquestra operações de Object Storage pós-commit:
// envia backups para buckets remotos conforme modo configurado (sync/offload/archive)
// com upload paralelo e retry com backoff exponencial.

package server

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nishisan-dev/n-backup/internal/config"
	"github.com/nishisan-dev/n-backup/internal/objstore"
)

// remoteKey constrói a chave remota a partir do prefixo do bucket e do caminho
// local relativo ao BaseDir do storage, preservando a hierarquia agent/backup/.
// Espelha exatamente o esquema do sync retroativo (sync_storage.go: Prefix +
// RelPath), garantindo um espelho 1:1 e evitando que dois agentes/backups com o
// mesmo timestamp colidam na mesma chave (sobrescrita/perda de dados).
func remoteKey(prefix, baseDir, localPath string) string {
	rel, err := filepath.Rel(baseDir, localPath)
	if err != nil || strings.HasPrefix(rel, "..") {
		// Fallback defensivo (localPath deveria estar sob baseDir).
		rel = filepath.Base(localPath)
	}
	return prefix + filepath.ToSlash(rel)
}

// PostCommitOrchestrator gerencia envio de backups para Object Storage após commit local.
type PostCommitOrchestrator struct {
	buckets  []bucketTarget
	logger   *slog.Logger
	maxRetry int // tentativas de retry (default: 3)
}

// bucketTarget agrupa config + backend instanciado para um bucket.
type bucketTarget struct {
	cfg     config.BucketConfig
	backend objstore.Backend
}

// PostCommitResult reporta o resultado das operações pós-commit.
type PostCommitResult struct {
	BucketName    string
	Mode          string
	Success       bool
	Error         error
	Duration      time.Duration
	BytesUploaded int64
}

// NewPostCommitOrchestrator cria um orchestrator a partir da lista de BucketConfigs.
// backendFactory permite injeção de mock em testes.
func NewPostCommitOrchestrator(
	buckets []config.BucketConfig,
	backendFactory func(cfg config.BucketConfig) (objstore.Backend, error),
	logger *slog.Logger,
) (*PostCommitOrchestrator, error) {
	if len(buckets) == 0 {
		return nil, nil // nenhum bucket = sem orquestrador
	}

	targets := make([]bucketTarget, 0, len(buckets))
	for _, bcfg := range buckets {
		backend, err := backendFactory(bcfg)
		if err != nil {
			return nil, fmt.Errorf("creating backend for bucket %q: %w", bcfg.Name, err)
		}
		targets = append(targets, bucketTarget{cfg: bcfg, backend: backend})
	}

	return &PostCommitOrchestrator{
		buckets:  targets,
		logger:   logger,
		maxRetry: 3,
	}, nil
}

// Execute processa os buckets pós-commit.
// finalPath: caminho do backup commitado.
// rotatedFiles: nomes dos arquivos removidos pelo Rotate (sem path completo).
// agentDir: diretório do agent onde reside o backup.
//
// Modos bloqueantes (offload) são aguardados antes do retorno.
// Modos não-bloqueantes (sync, archive) são executados em goroutines fire-and-forget.
// baseDir é o BaseDir do storage — usado para derivar a chave remota relativa
// (agent/backup/<arquivo>), espelhando o sync retroativo. agentDir é o diretório
// agent/backup que contém o backup e os rotacionados.
func (o *PostCommitOrchestrator) Execute(ctx context.Context, finalPath string, rotatedFiles []string, baseDir, agentDir string) []PostCommitResult {
	if o == nil || len(o.buckets) == 0 {
		return nil
	}

	var (
		wg         sync.WaitGroup
		mu         sync.Mutex
		results    []PostCommitResult
		blockingWg sync.WaitGroup
	)

	for _, bt := range o.buckets {
		bt := bt // capture para goroutine
		logger := o.logger.With("bucket", bt.cfg.Name, "mode", bt.cfg.Mode)

		// Offload bloqueia; sync e archive são fire-and-forget
		if bt.cfg.Mode == config.BucketModeOffload {
			blockingWg.Add(1)
		}
		wg.Add(1)

		go func() {
			defer wg.Done()
			if bt.cfg.Mode == config.BucketModeOffload {
				defer blockingWg.Done()
			}

			start := time.Now()
			var err error

			// Captura tamanho do arquivo antes do upload para registrar bytes_uploaded.
			var fileSize int64
			if bt.cfg.Mode == config.BucketModeSync || bt.cfg.Mode == config.BucketModeOffload {
				if fi, statErr := os.Stat(finalPath); statErr == nil {
					fileSize = fi.Size()
				}
			}

			switch bt.cfg.Mode {
			case config.BucketModeSync:
				err = o.executeSync(ctx, bt, finalPath, rotatedFiles, baseDir, agentDir, logger)
			case config.BucketModeOffload:
				err = o.executeOffload(ctx, bt, finalPath, baseDir, agentDir, logger)
			case config.BucketModeArchive:
				err = o.executeArchive(ctx, bt, rotatedFiles, baseDir, agentDir, logger)
			}

			result := PostCommitResult{
				BucketName:    bt.cfg.Name,
				Mode:          bt.cfg.Mode,
				Success:       err == nil,
				Error:         err,
				Duration:      time.Since(start),
				BytesUploaded: fileSize,
			}

			mu.Lock()
			results = append(results, result)
			mu.Unlock()

			if err != nil {
				logger.Error("bucket operation failed", "error", err, "duration", result.Duration)
			} else {
				logger.Info("bucket operation completed", "duration", result.Duration)
			}
		}()
	}

	// Aguarda modos bloqueantes (offload)
	blockingWg.Wait()

	// Aguarda todos (incluindo fire-and-forget que possam ter terminado rápido)
	wg.Wait()

	return results
}

// HasBlockingBuckets retorna true se há pelo menos um bucket no modo offload.
func (o *PostCommitOrchestrator) HasBlockingBuckets() bool {
	if o == nil {
		return false
	}
	for _, bt := range o.buckets {
		if bt.cfg.Mode == config.BucketModeOffload {
			return true
		}
	}
	return false
}

// executeSync: upload do backup + delete espelhado dos rotated.
// sync_strategy: safe (default) faz upload primeiro; space_efficient deleta primeiro.
func (o *PostCommitOrchestrator) executeSync(ctx context.Context, bt bucketTarget, finalPath string, rotatedFiles []string, baseDir, agentDir string, logger *slog.Logger) error {
	remotePath := remoteKey(bt.cfg.Prefix, baseDir, finalPath)

	mirrorDelete := func() {
		for _, name := range rotatedFiles {
			key := remoteKey(bt.cfg.Prefix, baseDir, filepath.Join(agentDir, name))
			if err := bt.backend.Delete(ctx, key); err != nil {
				logger.Warn("sync mirror delete failed (non-fatal)", "key", key, "error", err)
			} else {
				logger.Info("sync mirror deleted", "key", key)
			}
		}
	}

	if bt.cfg.SyncStrategy == config.SyncStrategySpaceEfficient {
		// Delete primeiro para liberar espaço no bucket, depois faz upload.
		mirrorDelete()
		if err := o.uploadWithRetry(ctx, bt.backend, finalPath, remotePath, logger); err != nil {
			return fmt.Errorf("sync upload: %w", err)
		}
		return nil
	}

	// Default (safe): upload primeiro, delete depois
	if err := o.uploadWithRetry(ctx, bt.backend, finalPath, remotePath, logger); err != nil {
		return fmt.Errorf("sync upload: %w", err)
	}
	mirrorDelete()
	return nil
}

// executeOffload: upload + delete local + rotate no bucket via retain.
func (o *PostCommitOrchestrator) executeOffload(ctx context.Context, bt bucketTarget, finalPath string, baseDir, agentDir string, logger *slog.Logger) error {
	remotePath := remoteKey(bt.cfg.Prefix, baseDir, finalPath)

	// Upload
	if err := o.uploadWithRetry(ctx, bt.backend, finalPath, remotePath, logger); err != nil {
		logger.Warn("offload upload failed — local file preserved", "error", err)
		return fmt.Errorf("offload upload: %w", err)
	}

	// Delete local
	if err := os.Remove(finalPath); err != nil {
		logger.Warn("offload: failed to remove local file", "path", finalPath, "error", err)
		// Não é erro fatal — o backup está safe no bucket
	} else {
		logger.Info("offload: local file removed", "path", finalPath)
	}

	// Rotate no bucket — ESCOPADO ao subpath agent/backup deste storage, para nunca
	// apagar backups de outros agentes/backups que compartilham o mesmo prefixo.
	if err := o.rotateBucket(ctx, bt, bucketScopePrefix(bt.cfg.Prefix, baseDir, agentDir), logger); err != nil {
		logger.Warn("offload: bucket rotation failed (non-fatal)", "error", err)
	}

	return nil
}

// executeArchive: upload dos arquivos rotated + rotate no bucket via retain.
func (o *PostCommitOrchestrator) executeArchive(ctx context.Context, bt bucketTarget, rotatedFiles []string, baseDir, agentDir string, logger *slog.Logger) error {
	if len(rotatedFiles) == 0 {
		logger.Info("archive: no rotated files to archive")
		return nil
	}

	for _, name := range rotatedFiles {
		localPath := filepath.Join(agentDir, name)
		remotePath := remoteKey(bt.cfg.Prefix, baseDir, localPath)

		// O arquivo pode já ter sido deletado pelo Rotate — tenta enviar se existir
		if _, err := os.Stat(localPath); os.IsNotExist(err) {
			logger.Warn("archive: rotated file not found (already deleted)", "file", name)
			continue
		}

		if err := o.uploadWithRetry(ctx, bt.backend, localPath, remotePath, logger); err != nil {
			logger.Warn("archive: upload failed for rotated file", "file", name, "error", err)
			continue // best-effort
		}
	}

	// Rotate no bucket — escopado ao subpath agent/backup deste storage.
	if err := o.rotateBucket(ctx, bt, bucketScopePrefix(bt.cfg.Prefix, baseDir, agentDir), logger); err != nil {
		logger.Warn("archive: bucket rotation failed (non-fatal)", "error", err)
	}

	return nil
}

// bucketScopePrefix retorna o prefixo de listagem que isola os objetos do
// agent/backup corrente (Prefix + agent/backup/), para que a rotação por retain
// nunca alcance objetos de outros agentes/backups sob o mesmo prefixo.
func bucketScopePrefix(prefix, baseDir, agentDir string) string {
	return remoteKey(prefix, baseDir, agentDir) + "/"
}

// rotateBucket aplica retain no bucket, removendo objetos excedentes DENTRO do
// scopePrefix (Prefix + agent/backup/). Escopar a listagem é essencial: sem isso,
// a rotação após o backup do agente A apagaria backups de B sob o mesmo prefixo —
// em offload (cópia primária no bucket) isso é perda permanente de dados.
func (o *PostCommitOrchestrator) rotateBucket(ctx context.Context, bt bucketTarget, scopePrefix string, logger *slog.Logger) error {
	objs, err := bt.backend.List(ctx, scopePrefix)
	if err != nil {
		return fmt.Errorf("listing bucket objects: %w", err)
	}

	// Assume que os nomes contêm timestamp e já estão ordenados por chave
	sort.Slice(objs, func(i, j int) bool {
		return objs[i].Key < objs[j].Key
	})

	if len(objs) <= bt.cfg.Retain {
		return nil
	}

	toRemove := objs[:len(objs)-bt.cfg.Retain]
	for _, obj := range toRemove {
		if err := bt.backend.Delete(ctx, obj.Key); err != nil {
			logger.Warn("bucket rotation: delete failed", "key", obj.Key, "error", err)
		} else {
			logger.Info("bucket rotation: deleted old backup", "key", obj.Key)
		}
	}

	return nil
}

// uploadWithRetry tenta upload com retry exponencial (backoff 1s → 4s → 16s).
// O timeout por inatividade é controlado internamente pelo stall detection do
// S3Backend — não há deadline global. Após falha definitiva, multipart
// uploads incompletos são limpos via AbortIncompleteUploads.
func (o *PostCommitOrchestrator) uploadWithRetry(ctx context.Context, backend objstore.Backend, localPath, remotePath string, logger *slog.Logger) error {
	var lastErr error
	for attempt := 0; attempt < o.maxRetry; attempt++ {
		err := backend.Upload(ctx, localPath, remotePath)

		if err == nil {
			return nil
		}

		lastErr = err
		backoff := time.Duration(math.Pow(4, float64(attempt))) * time.Second
		logger.Warn("upload attempt failed, retrying",
			"attempt", attempt+1,
			"max", o.maxRetry,
			"backoff", backoff,
			"error", err,
		)

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
	}

	// Limpeza: aborta multipart uploads incompletos para não deixar lixo
	if abortErr := backend.AbortIncompleteUploads(context.Background(), remotePath); abortErr != nil {
		logger.Warn("failed to abort incomplete multipart uploads", "key", remotePath, "error", abortErr)
	}

	return fmt.Errorf("upload failed after %d attempts: %w", o.maxRetry, lastErr)
}

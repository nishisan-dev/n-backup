// Copyright (c) 2025 Nishisan. All rights reserved.
// Use of this source code is governed by the N-Backup License (Non-Commercial Evaluation)
// that can be found in the LICENSE file.

// Package server implementa o servidor de backup (nbackup-server).
package server

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/nishisan-dev/n-backup/internal/config"
	"github.com/nishisan-dev/n-backup/internal/pki"
	"github.com/nishisan-dev/n-backup/internal/server/observability"
)

// sessionTTL é o tempo máximo que uma sessão parcial pode ficar ativa sem resume (1h).
const sessionTTL = 1 * time.Hour

// sessionCleanupInterval é o intervalo entre limpezas de sessões expiradas.
const sessionCleanupInterval = 5 * time.Minute

// Run inicia o servidor de backup e bloqueia até o context ser cancelado.
func Run(ctx context.Context, cfg *config.ServerConfig, logger *slog.Logger) error {
	// Configura TLS
	tlsCfg, err := pki.NewServerTLSConfig(cfg.TLS.CACert, cfg.TLS.ServerCert, cfg.TLS.ServerKey)
	if err != nil {
		return fmt.Errorf("configuring TLS: %w", err)
	}

	// Listener TLS
	ln, err := tls.Listen("tcp", cfg.Server.Listen, tlsCfg)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", cfg.Server.Listen, err)
	}
	defer ln.Close()

	logger.Info("server listening", "address", cfg.Server.Listen)

	// Locks por agent (para prevenir backups simultâneos do mesmo agent)
	locks := &sync.Map{}
	sessions := &sync.Map{}
	handler := NewHandler(cfg, logger, locks, sessions)

	// Web UI HTTP server (observabilidade). Inicializado ANTES de qualquer goroutine
	// que leia handler.Events/SessionHistory/etc. (a goroutine de cleanup abaixo),
	// para que a atribuição desses ponteiros aconteça-antes da leitura — evitando a
	// data race em que o cleanup os lia enquanto startWebUI ainda os atribuía.
	if cfg.WebUI.Enabled {
		startWebUI(ctx, cfg, handler, logger)
	}

	// Goroutine para cleanup de sessões expiradas
	go func() {
		ticker := time.NewTicker(sessionCleanupInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				handler.CleanupExpiredSessions(sessionTTL, logger)
			}
		}
	}()

	// Stats reporter — imprime métricas a cada 15s
	go handler.StartStatsReporter(ctx)

	// Chunk buffer drainer — desabilitado quando chunk_buffer.size é 0
	handler.StartChunkBuffer(ctx)

	// SIGUSR1: sync retroativo de storage com Object Storage
	syncSigCh := make(chan os.Signal, 1)
	signal.Notify(syncSigCh, syscall.SIGUSR1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-syncSigCh:
				logger.Info("SIGUSR1 received — triggering storage sync")
				go handler.SyncExistingStorage(ctx)
			}
		}
	}()

	// Goroutine para fechar o listener quando o context for cancelado
	go func() {
		<-ctx.Done()
		logger.Info("shutting down server")
		ln.Close()
	}()

	// Accept loop com backoff para prevenir hot loop em erros consecutivos
	consecutiveErrors := 0
	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				logger.Info("server shutdown complete")
				return nil
			default:
				consecutiveErrors++
				logger.Error("accepting connection", "error", err, "consecutive_errors", consecutiveErrors)
				if consecutiveErrors > 5 {
					delay := time.Duration(consecutiveErrors) * 100 * time.Millisecond
					if delay > 5*time.Second {
						delay = 5 * time.Second
					}
					time.Sleep(delay)
				}
				continue
			}
		}

		consecutiveErrors = 0
		go handler.HandleConnection(ctx, conn)
	}
}

// RunWithListener inicia o servidor com um listener já existente (para testes).
func RunWithListener(ctx context.Context, ln net.Listener, cfg *config.ServerConfig, logger *slog.Logger) error {
	locks := &sync.Map{}
	sessions := &sync.Map{}
	handler := NewHandler(cfg, logger, locks, sessions)

	// Web UI antes da goroutine de cleanup — ver comentário em Run (evita data race
	// na atribuição vs leitura dos ponteiros das stores de observabilidade).
	if cfg.WebUI.Enabled {
		startWebUI(ctx, cfg, handler, logger)
	}

	// Cleanup goroutine
	go func() {
		ticker := time.NewTicker(sessionCleanupInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				handler.CleanupExpiredSessions(sessionTTL, logger)
			}
		}
	}()

	// Stats reporter
	go handler.StartStatsReporter(ctx)

	// Chunk buffer drainer — desabilitado quando chunk_buffer.size é 0
	handler.StartChunkBuffer(ctx)

	go func() {
		<-ctx.Done()
		ln.Close()
	}()

	consecutiveErrors := 0
	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				return nil
			default:
				consecutiveErrors++
				logger.Error("accepting connection", "error", err, "consecutive_errors", consecutiveErrors)
				if consecutiveErrors > 5 {
					delay := time.Duration(consecutiveErrors) * 100 * time.Millisecond
					if delay > 5*time.Second {
						delay = 5 * time.Second
					}
					time.Sleep(delay)
				}
				continue
			}
		}

		consecutiveErrors = 0
		go handler.HandleConnection(ctx, conn)
	}
}

// startWebUI inicia o listener HTTP da SPA de observabilidade em background.
// O server é encerrado gracefully quando o context é cancelado.
func startWebUI(ctx context.Context, cfg *config.ServerConfig, handler *Handler, logger *slog.Logger) {
	acl := observability.NewACL(cfg.WebUI.ParsedCIDRs)

	// Cria EventStore com persistência JSONL
	store, err := observability.NewEventStore(cfg.WebUI.EventsFile, 1000, cfg.WebUI.EventsMaxLines)
	if err != nil {
		logger.Error("creating event store", "error", err, "path", cfg.WebUI.EventsFile)
		// Fallback: persiste em tmp
		store, _ = observability.NewEventStore(filepath.Join(os.TempDir(), "nbackup-events.jsonl"), 1000, cfg.WebUI.EventsMaxLines)
	}
	handler.Events = store

	// Cria store para histórico de sessões finalizadas
	sessionStore, err := observability.NewSessionHistoryStore(cfg.WebUI.SessionHistoryFile, 200, cfg.WebUI.SessionHistoryMaxLines)
	if err != nil {
		logger.Error("creating session history store", "error", err, "path", cfg.WebUI.SessionHistoryFile)
		sessionStore, _ = observability.NewSessionHistoryStore(filepath.Join(os.TempDir(), "nbackup-session-history.jsonl"), 200, cfg.WebUI.SessionHistoryMaxLines)
	}
	handler.SessionHistory = sessionStore

	activeStore, err := observability.NewActiveSessionStore(cfg.WebUI.ActiveSessionsFile, 4000, cfg.WebUI.ActiveSessionsMaxLines)
	if err != nil {
		logger.Error("creating active session store", "error", err, "path", cfg.WebUI.ActiveSessionsFile)
		activeStore, _ = observability.NewActiveSessionStore(filepath.Join(os.TempDir(), "nbackup-active-sessions.jsonl"), 4000, cfg.WebUI.ActiveSessionsMaxLines)
	}
	handler.ActiveSessionHistory = activeStore

	bucketStore, err := observability.NewBucketUploadStore(cfg.WebUI.BucketUploadFile, 200, cfg.WebUI.BucketUploadMaxLines)
	if err != nil {
		logger.Error("creating bucket upload store", "error", err, "path", cfg.WebUI.BucketUploadFile)
		bucketStore, _ = observability.NewBucketUploadStore(filepath.Join(os.TempDir(), "nbackup-bucket-uploads.jsonl"), 200, cfg.WebUI.BucketUploadMaxLines)
	}
	handler.BucketUploads = bucketStore

	router := observability.NewRouter(handler, cfg, acl, store)

	// Inicia scanner de storage com cache periódico
	handler.StartStorageScanner(ctx, cfg.WebUI.StorageScanInterval)
	logger.Info("storage scanner started", "interval", cfg.WebUI.StorageScanInterval)

	webSrv := &http.Server{
		Addr:              cfg.WebUI.Listen,
		Handler:           router,
		ReadTimeout:       cfg.WebUI.ReadTimeout,
		ReadHeaderTimeout: 2 * time.Second,
		WriteTimeout:      cfg.WebUI.WriteTimeout,
		IdleTimeout:       cfg.WebUI.IdleTimeout,
		MaxHeaderBytes:    1 << 20, // 1MB
	}

	go func() {
		logger.Info("web UI listening", "address", cfg.WebUI.Listen)
		if err := webSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("web UI server error", "error", err)
		}
	}()

	go func() {
		ticker := time.NewTicker(cfg.WebUI.ActiveSnapshotInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if handler.ActiveSessionHistory == nil {
					continue
				}
				sessions := handler.SessionsSnapshot()
				if len(sessions) == 0 {
					continue
				}
				now := time.Now()
				for _, sess := range sessions {
					handler.ActiveSessionHistory.PushSnapshot(sess, now)
				}
			}
		}
	}()

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := webSrv.Shutdown(shutdownCtx); err != nil {
			logger.Error("web UI shutdown error", "error", err)
		}
		if err := store.Close(); err != nil {
			logger.Error("event store close error", "error", err)
		}
		if sessionStore != nil {
			if err := sessionStore.Close(); err != nil {
				logger.Error("session history store close error", "error", err)
			}
		}
		if activeStore != nil {
			if err := activeStore.Close(); err != nil {
				logger.Error("active session store close error", "error", err)
			}
		}
		if bucketStore != nil {
			if err := bucketStore.Close(); err != nil {
				logger.Error("bucket upload store close error", "error", err)
			}
		}
		logger.Info("web UI shutdown complete")
	}()
}

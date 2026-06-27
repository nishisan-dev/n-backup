// Copyright (c) 2025 Nishisan. All rights reserved.
// Use of this source code is governed by the N-Backup License (Non-Commercial Evaluation)
// that can be found in the LICENSE file.

package agent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// teeWriter tests
// ---------------------------------------------------------------------------

// TestTeeWriter_WritesToBothDestinations verifica que teeWriter escreve
// nos dois writers na ordem correta.
func TestTeeWriter_WritesToBothDestinations(t *testing.T) {
	var a, b bytes.Buffer
	tw := &teeWriter{a: &a, b: &b}

	data := []byte("hello backup world")
	n, err := tw.Write(data)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if n != len(data) {
		t.Fatalf("expected %d bytes written, got %d", len(data), n)
	}

	if !bytes.Equal(a.Bytes(), data) {
		t.Errorf("writer a: expected %q, got %q", data, a.Bytes())
	}
	if !bytes.Equal(b.Bytes(), data) {
		t.Errorf("writer b: expected %q, got %q", data, b.Bytes())
	}
}

// TestTeeWriter_MultipleWrites verifica múltiplos writes acumulam.
func TestTeeWriter_MultipleWrites(t *testing.T) {
	var a, b bytes.Buffer
	tw := &teeWriter{a: &a, b: &b}

	tw.Write([]byte("chunk1"))
	tw.Write([]byte("chunk2"))
	tw.Write([]byte("chunk3"))

	expected := "chunk1chunk2chunk3"
	if a.String() != expected {
		t.Errorf("writer a: expected %q, got %q", expected, a.String())
	}
	if b.String() != expected {
		t.Errorf("writer b: expected %q, got %q", expected, b.String())
	}
}

// errWriter retorna erro na N-ésima escrita.
type errWriter struct {
	failAfter int
	count     int
}

func (ew *errWriter) Write(p []byte) (int, error) {
	ew.count++
	if ew.count > ew.failAfter {
		return 0, errors.New("injected write error")
	}
	return len(p), nil
}

// TestTeeWriter_FirstWriterError verifica que erro no primeiro writer é propagado.
func TestTeeWriter_FirstWriterError(t *testing.T) {
	a := &errWriter{failAfter: 0} // falha na primeira escrita
	b := &bytes.Buffer{}
	tw := &teeWriter{a: a, b: b}

	_, err := tw.Write([]byte("data"))
	if err == nil {
		t.Fatal("expected error from first writer")
	}
}

// TestTeeWriter_SecondWriterError verifica que erro no segundo writer é propagado.
func TestTeeWriter_SecondWriterError(t *testing.T) {
	a := &bytes.Buffer{}
	b := &errWriter{failAfter: 0} // falha na primeira escrita
	tw := &teeWriter{a: a, b: b}

	_, err := tw.Write([]byte("data"))
	if err == nil {
		t.Fatal("expected error from second writer")
	}
}

// shortWriter sempre escreve menos que len(p).
type shortWriter struct{}

func (sw *shortWriter) Write(p []byte) (int, error) {
	if len(p) > 1 {
		return 1, nil // escrita parcial
	}
	return len(p), nil
}

// TestTeeWriter_ShortWrite verifica que io.ErrShortWrite é retornado
// quando o primeiro writer escreve menos bytes que o pedido.
func TestTeeWriter_ShortWrite(t *testing.T) {
	a := &shortWriter{}
	b := &bytes.Buffer{}
	tw := &teeWriter{a: a, b: b}

	_, err := tw.Write([]byte("data"))
	if err != io.ErrShortWrite {
		t.Fatalf("expected io.ErrShortWrite, got %v", err)
	}
}

// TestTeeWriter_EmptyWrite verifica que escrita vazia funciona sem erros.
func TestTeeWriter_EmptyWrite(t *testing.T) {
	var a, b bytes.Buffer
	tw := &teeWriter{a: &a, b: &b}

	n, err := tw.Write([]byte{})
	if err != nil {
		t.Fatalf("Write empty: %v", err)
	}
	if n != 0 {
		t.Fatalf("expected 0 bytes written, got %d", n)
	}
}

// ---------------------------------------------------------------------------
// Constants tests
// ---------------------------------------------------------------------------

// TestBackupConstants verifica que as constantes possuem valores razoáveis.
func TestBackupConstants(t *testing.T) {
	if maxResumeAttempts < 1 {
		t.Errorf("maxResumeAttempts should be >= 1, got %d", maxResumeAttempts)
	}
	if resumeBackoff <= 0 {
		t.Errorf("resumeBackoff should be > 0, got %v", resumeBackoff)
	}
	if singleStreamACKPollInterval <= 0 {
		t.Errorf("singleStreamACKPollInterval should be > 0, got %v", singleStreamACKPollInterval)
	}
	if MaxBackupDuration <= 0 {
		t.Errorf("MaxBackupDuration should be > 0, got %v", MaxBackupDuration)
	}
}

// ---------------------------------------------------------------------------
// runSingleStreamAttempt lifecycle
// ---------------------------------------------------------------------------

// TestRunSingleStreamAttempt_ResumeJoinsGoroutines verifica que, quando uma
// tentativa falha (conexão cai), runSingleStreamAttempt retorna ssResume SOMENTE
// após encerrar (join) as goroutines de sender e ACK reader — nenhum sender
// obsoleto sobrevive para escrever na conexão da próxima tentativa (a race C1).
func TestRunSingleStreamAttempt_ResumeJoinsGoroutines(t *testing.T) {
	before := runtime.NumGoroutine()

	rb := NewRingBuffer(1 << 20)
	// Alimenta o ring buffer com dados a enviar (produtor "ainda rodando").
	payload := bytes.Repeat([]byte("x"), 256*1024)
	if _, err := rb.Write(payload); err != nil {
		t.Fatalf("seed write: %v", err)
	}

	clientConn, serverConn := net.Pipe()

	// Servidor: lê alguns bytes e fecha a conexão para forçar falha → resume.
	go func() {
		buf := make([]byte, 4096)
		read := 0
		for read < 64*1024 {
			n, err := serverConn.Read(buf)
			read += n
			if err != nil {
				break
			}
		}
		serverConn.Close()
	}()

	var sendOffset int64
	var sendMu sync.Mutex
	var pr *StreamResult
	var pe error
	producerDone := make(chan struct{}) // produtor nunca conclui nesta tentativa

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	type res struct {
		outcome ssAttemptResult
		err     error
	}
	resCh := make(chan res, 1)
	go func() {
		o, e := runSingleStreamAttempt(ctx, clientConn, rb, &sendOffset, &sendMu, producerDone, &pr, &pe, logger)
		resCh <- res{o, e}
	}()

	select {
	case r := <-resCh:
		if r.outcome != ssResume {
			t.Fatalf("expected ssResume on connection failure, got outcome=%d err=%v", r.outcome, r.err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("runSingleStreamAttempt did not return — goroutines not joined")
	}

	// As goroutines de sender/ack já foram encerradas (o retorno depende do join).
	// Confirma que não houve vazamento, com tolerância para o scheduler.
	leaked := true
	for i := 0; i < 50; i++ {
		if runtime.NumGoroutine() <= before+1 {
			leaked = false
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if leaked {
		t.Fatalf("goroutine leak after resume: before=%d after=%d", before, runtime.NumGoroutine())
	}
}

// Copyright (c) 2025 Nishisan. All rights reserved.
// Use of this source code is governed by the N-Backup License (Non-Commercial Evaluation)
// that can be found in the LICENSE file.

// stall_reader.go implementa um io.Reader wrapper que detecta inatividade
// (stall) durante uploads. Se nenhum byte for lido em stallTimeout,
// o contexto é cancelado automaticamente. Enquanto bytes fluírem,
// o upload continua indefinidamente — sem deadline global.

package objstore

import (
	"io"
	"sync"
	"time"
)

// defaultStallTimeout é o tempo máximo de inatividade antes de cancelar.
// Pode ser overridden via configuração do bucket (stall_timeout).
const defaultStallTimeout = 5 * time.Minute

// stallDetectReader wraps an io.Reader and cancels a context if no data
// flows for longer than stallTimeout. Cada Read bem-sucedido apenas registra o
// instante da última atividade; o timer, ao disparar, compara contra esse
// instante e re-arma se houve leitura recente, em vez de resetar o timer no
// caminho de leitura. Isso elimina a race timer-fire-vs-Reset em que o callback
// cancelava um upload saudável que acabara de progredir.
type stallDetectReader struct {
	inner        io.Reader
	stallTimeout time.Duration
	cancelFunc   func() // cancela o contexto do upload

	mu           sync.Mutex
	timer        *time.Timer
	stopped      bool
	lastReadNano int64 // UnixNano do último Read com n>0 (protegido por mu)
}

// newStallDetectReader cria um reader com detecção de stall.
// cancelFunc será chamado se a leitura parar por mais de stallTimeout.
func newStallDetectReader(inner io.Reader, stallTimeout time.Duration, cancelFunc func()) *stallDetectReader {
	if stallTimeout <= 0 {
		stallTimeout = defaultStallTimeout
	}

	r := &stallDetectReader{
		inner:        inner,
		stallTimeout: stallTimeout,
		cancelFunc:   cancelFunc,
		lastReadNano: time.Now().UnixNano(),
	}

	r.timer = time.AfterFunc(stallTimeout, r.onTimeout)

	return r
}

// onTimeout é invocado pelo timer. Se houve leitura dentro de stallTimeout,
// re-arma para o tempo restante (falso alarme — atividade recente). Caso
// contrário, cancela o upload por inatividade.
func (r *stallDetectReader) onTimeout() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return
	}

	sinceRead := time.Since(time.Unix(0, r.lastReadNano))
	if sinceRead < r.stallTimeout {
		// Atividade recente — re-arma para o restante da janela.
		r.timer.Reset(r.stallTimeout - sinceRead)
		return
	}

	r.stopped = true
	r.cancelFunc()
}

// Read lê do reader interno e registra o instante da última leitura bem-sucedida
// (n > 0). O timer de inatividade não é resetado aqui — apenas o timestamp é
// atualizado, evitando a corrida entre Reset e o disparo do timer.
func (r *stallDetectReader) Read(p []byte) (int, error) {
	n, err := r.inner.Read(p)
	if n > 0 {
		r.mu.Lock()
		r.lastReadNano = time.Now().UnixNano()
		r.mu.Unlock()
	}
	return n, err
}

// Close para o timer de stall detection. Deve ser chamado após o upload
// completar (sucesso ou falha) para evitar leak da goroutine do timer.
func (r *stallDetectReader) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopped = true
	r.timer.Stop()
}

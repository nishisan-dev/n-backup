// Copyright (c) 2025 Nishisan. All rights reserved.
// Use of this source code is governed by the N-Backup License (Non-Commercial Evaluation)
// that can be found in the LICENSE file.

package server

import (
	"sync"
	"testing"
)

// TestParallelSession_ControlLostNoRace exercita o padrão de leitura usado por
// handleParallelBackup (snapshot via controlLostChan + select) concorrente com
// signalControlLost + resetControlLost da reconexão do control channel. Sob -race,
// ler o campo ControlLost direto no select (comportamento anterior) seria
// sinalizado como data race; o getter sob mutex é seguro.
func TestParallelSession_ControlLostNoRace(t *testing.T) {
	ps := &ParallelSession{ControlLost: make(chan struct{})}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(2)

	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			ch := ps.controlLostChan()
			select {
			case <-ch:
			default:
			}
		}
	}()

	go func() {
		defer wg.Done()
		for i := 0; i < 2000; i++ {
			ps.signalControlLost()
			ps.resetControlLost()
		}
		close(stop)
	}()

	wg.Wait()
}

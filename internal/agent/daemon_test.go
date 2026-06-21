// Copyright (c) 2025 Nishisan. All rights reserved.
// Use of this source code is governed by the N-Backup License (Non-Commercial Evaluation)
// that can be found in the LICENSE file.

package agent

import (
	"testing"

	"github.com/nishisan-dev/n-backup/internal/config"
)

func TestValidateParallelControlChannel(t *testing.T) {
	disabled := false
	cfg := &config.AgentConfig{
		Daemon:  config.DaemonInfo{ControlChannel: config.ControlChannelConfig{Enabled: &disabled}},
		Backups: []config.BackupEntry{{Name: "parallel", Parallels: 2}},
	}
	if err := validateParallelControlChannel(cfg); err == nil {
		t.Fatal("expected parallel backup without control channel to be rejected")
	}

	enabled := true
	cfg.Daemon.ControlChannel.Enabled = &enabled
	if err := validateParallelControlChannel(cfg); err != nil {
		t.Fatalf("expected enabled control channel to be accepted: %v", err)
	}
}

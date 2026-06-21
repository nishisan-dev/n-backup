// Copyright (c) 2025 Nishisan. All rights reserved.
// Use of this source code is governed by the N-Backup License (Non-Commercial Evaluation)
// that can be found in the LICENSE file.

package protocol

import (
	"bytes"
	"testing"
)

func TestControlPing_RoundTrip(t *testing.T) {
	var buf bytes.Buffer
	ts := int64(1739700000000000000) // UnixNano fixo

	if err := WriteControlPing(&buf, ts); err != nil {
		t.Fatalf("WriteControlPing failed: %v", err)
	}

	// Verifica tamanho do frame: 4B magic + 8B timestamp = 12B
	if buf.Len() != 12 {
		t.Fatalf("expected 12 bytes, got %d", buf.Len())
	}

	got, err := ReadControlPing(&buf)
	if err != nil {
		t.Fatalf("ReadControlPing failed: %v", err)
	}

	if got != ts {
		t.Errorf("timestamp mismatch: want %d, got %d", ts, got)
	}
}

func TestControlPong_RoundTrip(t *testing.T) {
	var buf bytes.Buffer
	ts := int64(1739700000000000000)
	load := float32(0.42)
	disk := uint32(102400)

	if err := WriteControlPong(&buf, ts, load, disk); err != nil {
		t.Fatalf("WriteControlPong failed: %v", err)
	}

	// Verifica tamanho do frame: 4B magic + 8B timestamp + 4B load + 4B disk = 20B
	if buf.Len() != 20 {
		t.Fatalf("expected 20 bytes, got %d", buf.Len())
	}

	got, err := ReadControlPong(&buf)
	if err != nil {
		t.Fatalf("ReadControlPong failed: %v", err)
	}

	if got.Timestamp != ts {
		t.Errorf("timestamp: want %d, got %d", ts, got.Timestamp)
	}
	if got.ServerLoad != load {
		t.Errorf("server_load: want %f, got %f", load, got.ServerLoad)
	}
	if got.DiskFree != disk {
		t.Errorf("disk_free: want %d, got %d", disk, got.DiskFree)
	}
}

func TestControlPing_InvalidMagic(t *testing.T) {
	buf := bytes.NewBufferString("BAD!12345678")
	_, err := ReadControlPing(buf)
	if err == nil {
		t.Fatal("expected error for invalid magic")
	}
}

func TestControlPong_InvalidMagic(t *testing.T) {
	buf := bytes.NewBufferString("BAD!1234567890123456")
	_, err := ReadControlPong(buf)
	if err == nil {
		t.Fatal("expected error for invalid magic")
	}
}

func TestControlPong_ZeroValues(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteControlPong(&buf, 0, 0.0, 0); err != nil {
		t.Fatalf("WriteControlPong failed: %v", err)
	}

	got, err := ReadControlPong(&buf)
	if err != nil {
		t.Fatalf("ReadControlPong failed: %v", err)
	}

	if got.Timestamp != 0 || got.ServerLoad != 0.0 || got.DiskFree != 0 {
		t.Errorf("expected zero values, got %+v", got)
	}
}

func TestControlPong_MaxLoad(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteControlPong(&buf, 0, 1.0, 4294967295); err != nil {
		t.Fatalf("WriteControlPong failed: %v", err)
	}

	got, err := ReadControlPong(&buf)
	if err != nil {
		t.Fatalf("ReadControlPong failed: %v", err)
	}

	if got.ServerLoad != 1.0 {
		t.Errorf("server_load: want 1.0, got %f", got.ServerLoad)
	}
	if got.DiskFree != 4294967295 {
		t.Errorf("disk_free: want max uint32, got %d", got.DiskFree)
	}
}

func TestReadControlMagic(t *testing.T) {
	tests := []struct {
		name  string
		magic [4]byte
	}{
		{"CPNG", MagicControlPing},
		{"CROT", MagicControlRotate},
		{"CRAK", MagicControlRotateACK},
		{"CADM", MagicControlAdmit},
		{"CDFE", MagicControlDefer},
		{"CABT", MagicControlAbort},
		{"CPRG", MagicControlProgress},
		{"CSTS", MagicControlStats},
		{"CASS", MagicControlAutoScaleStats},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buf := bytes.NewBuffer(tt.magic[:])
			got, err := ReadControlMagic(buf)
			if err != nil {
				t.Fatalf("ReadControlMagic failed: %v", err)
			}
			if got != tt.magic {
				t.Errorf("magic mismatch: want %q, got %q", tt.magic, got)
			}
		})
	}
}

func TestControlRotate_RoundTrip(t *testing.T) {
	var buf bytes.Buffer
	sessionID := "session-rotate"
	streamIdx := uint8(3)

	if err := WriteControlRotate(&buf, sessionID, streamIdx); err != nil {
		t.Fatalf("WriteControlRotate failed: %v", err)
	}

	if buf.Len() != 6+len(sessionID) {
		t.Fatalf("unexpected frame size %d", buf.Len())
	}

	got, err := ReadControlRotate(&buf)
	if err != nil {
		t.Fatalf("ReadControlRotate failed: %v", err)
	}

	if got.SessionID != sessionID || got.StreamIndex != streamIdx {
		t.Errorf("rotate: want %s/%d, got %s/%d", sessionID, streamIdx, got.SessionID, got.StreamIndex)
	}
}

func TestControlRotate_InvalidMagic(t *testing.T) {
	buf := bytes.NewBufferString("BAD!X")
	_, err := ReadControlRotate(buf)
	if err == nil {
		t.Fatal("expected error for invalid magic")
	}
}

func TestControlRotateACK_RoundTrip(t *testing.T) {
	var buf bytes.Buffer
	sessionID := "session-ack"
	streamIdx := uint8(7)

	if err := WriteControlRotateACK(&buf, sessionID, streamIdx); err != nil {
		t.Fatalf("WriteControlRotateACK failed: %v", err)
	}

	if buf.Len() != 6+len(sessionID) {
		t.Fatalf("unexpected frame size %d", buf.Len())
	}

	got, err := ReadControlRotateACK(&buf)
	if err != nil {
		t.Fatalf("ReadControlRotateACK failed: %v", err)
	}

	if got.SessionID != sessionID || got.StreamIndex != streamIdx {
		t.Errorf("rotate ack: want %s/%d, got %s/%d", sessionID, streamIdx, got.SessionID, got.StreamIndex)
	}
}

func TestControlRotateACK_InvalidMagic(t *testing.T) {
	buf := bytes.NewBufferString("BAD!X")
	_, err := ReadControlRotateACK(buf)
	if err == nil {
		t.Fatal("expected error for invalid magic")
	}
}

func TestControlRotate_PayloadAfterMagic(t *testing.T) {
	var buf bytes.Buffer
	sessionID := "session-payload"
	streamIdx := uint8(5)
	WriteControlRotate(&buf, sessionID, streamIdx)

	// Lê magic separado
	magic, err := ReadControlMagic(&buf)
	if err != nil {
		t.Fatalf("ReadControlMagic failed: %v", err)
	}
	if magic != MagicControlRotate {
		t.Fatalf("expected CROT magic, got %q", magic)
	}

	// Lê payload
	gotSessionID, got, err := ReadControlRotatePayload(&buf)
	if err != nil {
		t.Fatalf("ReadControlRotatePayload failed: %v", err)
	}
	if gotSessionID != sessionID || got != streamIdx {
		t.Errorf("stream index: want %d, got %d", streamIdx, got)
	}
}

func TestControlRotateACK_PayloadAfterMagic(t *testing.T) {
	var buf bytes.Buffer
	sessionID := "session-ack-payload"
	streamIdx := uint8(2)
	WriteControlRotateACK(&buf, sessionID, streamIdx)

	magic, _ := ReadControlMagic(&buf)
	if magic != MagicControlRotateACK {
		t.Fatalf("expected CRAK magic, got %q", magic)
	}

	gotSessionID, got, err := ReadControlRotateACKPayload(&buf)
	if err != nil {
		t.Fatalf("ReadControlRotateACKPayload failed: %v", err)
	}
	if gotSessionID != sessionID || got != streamIdx {
		t.Errorf("stream index: want %d, got %d", streamIdx, got)
	}
}

func TestControlAdmit_RoundTrip(t *testing.T) {
	var buf bytes.Buffer
	slotID := uint8(4)

	if err := WriteControlAdmit(&buf, slotID); err != nil {
		t.Fatalf("WriteControlAdmit failed: %v", err)
	}
	if buf.Len() != 5 {
		t.Fatalf("expected 5 bytes, got %d", buf.Len())
	}

	magic, _ := ReadControlMagic(&buf)
	if magic != MagicControlAdmit {
		t.Fatalf("expected CADM magic, got %q", magic)
	}
	got, err := ReadControlAdmitPayload(&buf)
	if err != nil {
		t.Fatalf("ReadControlAdmitPayload failed: %v", err)
	}
	if got != slotID {
		t.Errorf("slot ID: want %d, got %d", slotID, got)
	}
}

func TestControlDefer_RoundTrip(t *testing.T) {
	var buf bytes.Buffer
	waitMin := uint32(15)

	if err := WriteControlDefer(&buf, waitMin); err != nil {
		t.Fatalf("WriteControlDefer failed: %v", err)
	}
	if buf.Len() != 8 {
		t.Fatalf("expected 8 bytes, got %d", buf.Len())
	}

	magic, _ := ReadControlMagic(&buf)
	if magic != MagicControlDefer {
		t.Fatalf("expected CDFE magic, got %q", magic)
	}
	got, err := ReadControlDeferPayload(&buf)
	if err != nil {
		t.Fatalf("ReadControlDeferPayload failed: %v", err)
	}
	if got != waitMin {
		t.Errorf("wait minutes: want %d, got %d", waitMin, got)
	}
}

func TestControlAbort_RoundTrip(t *testing.T) {
	var buf bytes.Buffer
	reason := AbortReasonDiskFull

	if err := WriteControlAbort(&buf, reason); err != nil {
		t.Fatalf("WriteControlAbort failed: %v", err)
	}
	if buf.Len() != 8 {
		t.Fatalf("expected 8 bytes, got %d", buf.Len())
	}

	magic, _ := ReadControlMagic(&buf)
	if magic != MagicControlAbort {
		t.Fatalf("expected CABT magic, got %q", magic)
	}
	got, err := ReadControlAbortPayload(&buf)
	if err != nil {
		t.Fatalf("ReadControlAbortPayload failed: %v", err)
	}
	if got != reason {
		t.Errorf("reason: want %d, got %d", reason, got)
	}
}

func TestControlPong_PayloadAfterMagic(t *testing.T) {
	var buf bytes.Buffer
	ts := int64(1739700000000000000)
	load := float32(0.75)
	disk := uint32(50000)

	WriteControlPong(&buf, ts, load, disk)

	magic, _ := ReadControlMagic(&buf)
	if magic != MagicControlPing {
		t.Fatalf("expected CPNG magic, got %q", magic)
	}

	got, err := ReadControlPongPayload(&buf)
	if err != nil {
		t.Fatalf("ReadControlPongPayload failed: %v", err)
	}
	if got.Timestamp != ts {
		t.Errorf("timestamp: want %d, got %d", ts, got.Timestamp)
	}
	if got.ServerLoad != load {
		t.Errorf("server_load: want %f, got %f", load, got.ServerLoad)
	}
	if got.DiskFree != disk {
		t.Errorf("disk_free: want %d, got %d", disk, got.DiskFree)
	}
}

func TestControlPing_PayloadAfterMagic(t *testing.T) {
	var buf bytes.Buffer
	ts := int64(1739700000000000000)

	WriteControlPing(&buf, ts)

	magic, _ := ReadControlMagic(&buf)
	if magic != MagicControlPing {
		t.Fatalf("expected CPNG magic, got %q", magic)
	}

	got, err := ReadControlPingPayload(&buf)
	if err != nil {
		t.Fatalf("ReadControlPingPayload failed: %v", err)
	}
	if got != ts {
		t.Errorf("timestamp: want %d, got %d", ts, got)
	}
}

func TestControlProgress_RoundTrip(t *testing.T) {
	var buf bytes.Buffer
	sessionID := "session-progress"
	total := uint32(15000)
	sent := uint32(3200)

	if err := WriteControlProgress(&buf, sessionID, total, sent, true); err != nil {
		t.Fatalf("WriteControlProgress failed: %v", err)
	}
	if buf.Len() != 14+len(sessionID) {
		t.Fatalf("unexpected frame size %d", buf.Len())
	}

	got, err := ReadControlProgress(&buf)
	if err != nil {
		t.Fatalf("ReadControlProgress failed: %v", err)
	}
	if got.SessionID != sessionID {
		t.Errorf("session id: want %s, got %s", sessionID, got.SessionID)
	}
	if got.TotalObjects != total {
		t.Errorf("total_objects: want %d, got %d", total, got.TotalObjects)
	}
	if got.ObjectsSent != sent {
		t.Errorf("objects_sent: want %d, got %d", sent, got.ObjectsSent)
	}
	if !got.WalkComplete {
		t.Error("walk_complete: want true, got false")
	}
}

func TestControlProgress_WalkIncomplete(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteControlProgress(&buf, "session-incomplete", 500, 100, false); err != nil {
		t.Fatalf("WriteControlProgress failed: %v", err)
	}

	got, err := ReadControlProgress(&buf)
	if err != nil {
		t.Fatalf("ReadControlProgress failed: %v", err)
	}
	if got.WalkComplete {
		t.Error("walk_complete: want false, got true")
	}
}

func TestControlProgress_InvalidMagic(t *testing.T) {
	buf := bytes.NewBufferString("BAD!123456789")
	_, err := ReadControlProgress(buf)
	if err == nil {
		t.Fatal("expected error for invalid magic")
	}
}

func TestControlProgress_PayloadAfterMagic(t *testing.T) {
	var buf bytes.Buffer
	sessionID := "session-progress-payload"
	total := uint32(8000)
	sent := uint32(4500)
	WriteControlProgress(&buf, sessionID, total, sent, true)

	magic, _ := ReadControlMagic(&buf)
	if magic != MagicControlProgress {
		t.Fatalf("expected CPRG magic, got %q", magic)
	}

	got, err := ReadControlProgressPayload(&buf)
	if err != nil {
		t.Fatalf("ReadControlProgressPayload failed: %v", err)
	}
	if got.SessionID != sessionID {
		t.Errorf("session id: want %s, got %s", sessionID, got.SessionID)
	}
	if got.TotalObjects != total {
		t.Errorf("total: want %d, got %d", total, got.TotalObjects)
	}
	if got.ObjectsSent != sent {
		t.Errorf("sent: want %d, got %d", sent, got.ObjectsSent)
	}
	if !got.WalkComplete {
		t.Error("walk_complete: want true, got false")
	}
}

func TestControlStatsPayload_RoundTrip(t *testing.T) {
	var buf bytes.Buffer
	cpu := float32(45.5)
	mem := float32(72.3)
	disk := float32(88.1)
	load := float32(2.15)

	if err := WriteControlStatsPayload(&buf, cpu, mem, disk, load); err != nil {
		t.Fatalf("WriteControlStatsPayload failed: %v", err)
	}

	// Payload sem magic: 4 × float32 = 16B
	if buf.Len() != 16 {
		t.Fatalf("expected 16 bytes, got %d", buf.Len())
	}

	got, err := ReadControlStatsPayload(&buf)
	if err != nil {
		t.Fatalf("ReadControlStatsPayload failed: %v", err)
	}

	if got.CPUPercent != cpu {
		t.Errorf("cpu: want %f, got %f", cpu, got.CPUPercent)
	}
	if got.MemoryPercent != mem {
		t.Errorf("mem: want %f, got %f", mem, got.MemoryPercent)
	}
	if got.DiskUsagePercent != disk {
		t.Errorf("disk: want %f, got %f", disk, got.DiskUsagePercent)
	}
	if got.LoadAverage != load {
		t.Errorf("load: want %f, got %f", load, got.LoadAverage)
	}
}

func TestControlAutoScaleStats_RoundTrip(t *testing.T) {
	var buf bytes.Buffer
	sessionID := "session-autoscale"
	stats := &ControlAutoScaleStats{
		Efficiency:    0.85,
		ProducerMBs:   12.5,
		DrainMBs:      10.625,
		ActiveStreams: 4,
		MaxStreams:    8,
		State:         AutoScaleStateStable,
		ProbeActive:   0,
	}

	if err := WriteControlAutoScaleStats(&buf, sessionID, stats); err != nil {
		t.Fatalf("WriteControlAutoScaleStats failed: %v", err)
	}

	if buf.Len() != 21+len(sessionID) {
		t.Fatalf("unexpected frame size %d", buf.Len())
	}

	got, err := ReadControlAutoScaleStats(&buf)
	if err != nil {
		t.Fatalf("ReadControlAutoScaleStats failed: %v", err)
	}

	if got.SessionID != sessionID {
		t.Errorf("session id: want %s, got %s", sessionID, got.SessionID)
	}
	if got.Efficiency != stats.Efficiency {
		t.Errorf("efficiency: want %f, got %f", stats.Efficiency, got.Efficiency)
	}
	if got.ProducerMBs != stats.ProducerMBs {
		t.Errorf("producer_mbs: want %f, got %f", stats.ProducerMBs, got.ProducerMBs)
	}
	if got.DrainMBs != stats.DrainMBs {
		t.Errorf("drain_mbs: want %f, got %f", stats.DrainMBs, got.DrainMBs)
	}
	if got.ActiveStreams != stats.ActiveStreams {
		t.Errorf("active_streams: want %d, got %d", stats.ActiveStreams, got.ActiveStreams)
	}
	if got.MaxStreams != stats.MaxStreams {
		t.Errorf("max_streams: want %d, got %d", stats.MaxStreams, got.MaxStreams)
	}
	if got.State != stats.State {
		t.Errorf("state: want %d, got %d", stats.State, got.State)
	}
	if got.ProbeActive != stats.ProbeActive {
		t.Errorf("probe_active: want %d, got %d", stats.ProbeActive, got.ProbeActive)
	}
}

func TestControlAutoScaleStats_PayloadAfterMagic(t *testing.T) {
	var buf bytes.Buffer
	sessionID := "session-autoscale-payload"
	stats := &ControlAutoScaleStats{
		Efficiency:    1.25,
		ProducerMBs:   20.0,
		DrainMBs:      16.0,
		ActiveStreams: 6,
		MaxStreams:    8,
		State:         AutoScaleStateProbing,
		ProbeActive:   1,
	}
	WriteControlAutoScaleStats(&buf, sessionID, stats)

	magic, _ := ReadControlMagic(&buf)
	if magic != MagicControlAutoScaleStats {
		t.Fatalf("expected CASS magic, got %q", magic)
	}

	got, err := ReadControlAutoScaleStatsPayload(&buf)
	if err != nil {
		t.Fatalf("ReadControlAutoScaleStatsPayload failed: %v", err)
	}
	if got.SessionID != sessionID {
		t.Errorf("session id: want %s, got %s", sessionID, got.SessionID)
	}
	if got.Efficiency != stats.Efficiency {
		t.Errorf("efficiency: want %f, got %f", stats.Efficiency, got.Efficiency)
	}
	if got.ActiveStreams != stats.ActiveStreams {
		t.Errorf("active_streams: want %d, got %d", stats.ActiveStreams, got.ActiveStreams)
	}
	if got.State != AutoScaleStateProbing {
		t.Errorf("state: want %d, got %d", AutoScaleStateProbing, got.State)
	}
	if got.ProbeActive != 1 {
		t.Errorf("probe_active: want 1, got %d", got.ProbeActive)
	}
}

func TestControlAutoScaleStats_InvalidMagic(t *testing.T) {
	buf := bytes.NewBufferString("BAD!1234567890123456")
	_, err := ReadControlAutoScaleStats(buf)
	if err == nil {
		t.Fatal("expected error for invalid magic")
	}
}

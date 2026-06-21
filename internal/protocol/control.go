// Copyright (c) 2025 Nishisan. All rights reserved.
// Use of this source code is governed by the N-Backup License (Non-Commercial Evaluation)
// that can be found in the LICENSE file.

package protocol

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
)

// MagicControl é o magic byte enviado pelo agent ao conectar no canal de controle.
var MagicControl = [4]byte{'C', 'T', 'R', 'L'}

// MagicControlPing é o magic para frames ControlPing/ControlPong.
var MagicControlPing = [4]byte{'C', 'P', 'N', 'G'}

// MagicControlRotate é o magic para frames ControlRotate (Server → Agent).
var MagicControlRotate = [4]byte{'C', 'R', 'O', 'T'}

// MagicControlRotateACK é o magic para frames ControlRotateACK (Agent → Server).
var MagicControlRotateACK = [4]byte{'C', 'R', 'A', 'K'}

// MagicControlAdmit é o magic para frames ControlAdmit (Server → Agent).
var MagicControlAdmit = [4]byte{'C', 'A', 'D', 'M'}

// MagicControlDefer é o magic para frames ControlDefer (Server → Agent).
var MagicControlDefer = [4]byte{'C', 'D', 'F', 'E'}

// MagicControlAbort é o magic para frames ControlAbort (Server → Agent).
var MagicControlAbort = [4]byte{'C', 'A', 'B', 'T'}

// MagicControlProgress é o magic para frames ControlProgress (Agent → Server).
var MagicControlProgress = [4]byte{'C', 'P', 'R', 'G'}

// MagicControlStats é o magic para frames ControlStats (Agent → Server).
var MagicControlStats = [4]byte{'C', 'S', 'T', 'S'}

// MagicControlAutoScaleStats é o magic para frames ControlAutoScaleStats (Agent → Server).
var MagicControlAutoScaleStats = [4]byte{'C', 'A', 'S', 'S'}

// MagicControlIngestionDone é o magic para frames ControlIngestionDone (Agent → Server).
// Sinaliza explicitamente que o agent terminou de enviar todos os chunks com sucesso.
// Formato: [Magic "CIDN" 4B] [SessionIDLen 1B] [SessionID].
var MagicControlIngestionDone = [4]byte{'C', 'I', 'D', 'N'}

// MagicControlSlotPark é o magic para frames ControlSlotPark (Agent → Server).
// Sinaliza que o agent vai parar de enviar por um slot (scale-down).
var MagicControlSlotPark = [4]byte{'C', 'S', 'L', 'P'}

// MagicControlSlotResume é o magic para frames ControlSlotResume (Agent → Server).
// Sinaliza que o agent vai retomar envio por um slot (scale-up).
var MagicControlSlotResume = [4]byte{'C', 'S', 'L', 'R'}

// ControlPing é enviado pelo agent para o server no canal de controle.
// Formato: [Magic "CPNG" 4B] [Timestamp int64 8B]
type ControlPing struct {
	Timestamp int64 // UnixNano do momento do envio
}

// ControlPong é a resposta do server ao ControlPing.
// Formato: [Magic "CPNG" 4B] [Timestamp int64 8B] [ServerLoad float32 4B] [DiskFree uint32 4B]
type ControlPong struct {
	Timestamp  int64   // Echo do timestamp do ping (para cálculo de RTT)
	ServerLoad float32 // Carga do server (0.0 a 1.0)
	DiskFree   uint32  // Espaço livre em disco (MB)
}

// ControlRotate é enviado pelo server ao agent para solicitar rotação graceful de um stream.
// Formato: [Magic "CROT" 4B] [SessionIDLen 1B] [SessionID] [StreamIndex uint8 1B]
type ControlRotate struct {
	SessionID   string
	StreamIndex uint8 // Índice do stream a rotacionar
}

// ControlRotateACK é enviado pelo agent ao server confirmando que o stream foi drenado.
// Formato: [Magic "CRAK" 4B] [SessionIDLen 1B] [SessionID] [StreamIndex uint8 1B]
type ControlRotateACK struct {
	SessionID   string
	StreamIndex uint8 // Índice do stream drenado
}

// ControlAdmit é enviado pelo server ao agent para autorizar início de backup em um slot.
// Formato: [Magic "CADM" 4B] [SlotID uint8 1B]
type ControlAdmit struct {
	SlotID uint8
}

// ControlDefer é enviado pelo server ao agent pedindo que espere antes de iniciar backup.
// Formato: [Magic "CDFE" 4B] [WaitMinutes uint32 4B]
type ControlDefer struct {
	WaitMinutes uint32
}

// ControlAbort é enviado pelo server ao agent para abortar um backup em andamento.
// Formato: [Magic "CABT" 4B] [Reason uint32 4B]
type ControlAbort struct {
	Reason uint32
}

// Abort reasons.
const (
	AbortReasonDiskFull    uint32 = 1
	AbortReasonServerBusy  uint32 = 2
	AbortReasonMaintenance uint32 = 3
	AbortReasonChunkLost   uint32 = 4 // chunk irrecuperável (ring buffer sobrescrito)
)

// ControlProgress é enviado pelo agent ao server para reportar progresso do backup.
// Formato: [Magic "CPRG" 4B] [SessionIDLen 1B] [SessionID] [TotalObjects uint32 4B] [ObjectsSent uint32 4B] [Flags uint8 1B]
// Flags: bit 0 = WalkComplete (1 = prescan finalizado, total confiável)
type ControlProgress struct {
	SessionID    string
	TotalObjects uint32
	ObjectsSent  uint32
	WalkComplete bool
}

// ControlStats é enviado pelo agent ao server para reportar métricas de sistema.
// Formato: [Magic "CSTS" 4B] [CPU float32 4B] [Mem float32 4B] [Disk float32 4B] [Load float32 4B]
type ControlStats struct {
	CPUPercent       float32
	MemoryPercent    float32
	DiskUsagePercent float32
	LoadAverage      float32
}

// Auto-scaler state constants.
const (
	AutoScaleStateStable    uint8 = 0
	AutoScaleStateScalingUp uint8 = 1
	AutoScaleStateScaleDown uint8 = 2
	AutoScaleStateProbing   uint8 = 3
)

// ControlAutoScaleStats é enviado pelo agent ao server para reportar métricas do auto-scaler.
// Formato: [Magic "CASS" 4B] [Efficiency float32 4B] [ProducerMBs float32 4B]
//
//	[DrainMBs float32 4B] [ActiveStreams uint8 1B] [MaxStreams uint8 1B]
//	[State uint8 1B] [ProbeActive uint8 1B]
//
// Payload: 16B após o SessionID.
type ControlAutoScaleStats struct {
	SessionID     string
	Efficiency    float32 // ratio producer/drain
	ProducerMBs   float32 // taxa de produção MB/s
	DrainMBs      float32 // taxa de consumo MB/s
	ActiveStreams uint8   // streams ativos
	MaxStreams    uint8   // máximo configurado
	State         uint8   // AutoScaleState*
	ProbeActive   uint8   // 1 se probe em andamento
}

// ReadControlMagic lê os 4 bytes de magic do canal de controle.
// Usado pelo dispatcher full-duplex para determinar o tipo de frame antes de parsear.
func ReadControlMagic(r io.Reader) ([4]byte, error) {
	var magic [4]byte
	if _, err := io.ReadFull(r, magic[:]); err != nil {
		return magic, fmt.Errorf("reading control magic: %w", err)
	}
	return magic, nil
}

// WriteControlPing escreve o frame ControlPing (Agent → Server).
func WriteControlPing(w io.Writer, timestamp int64) error {
	buf := make([]byte, 12) // 4B magic + 8B timestamp
	copy(buf[0:4], MagicControlPing[:])
	binary.BigEndian.PutUint64(buf[4:12], uint64(timestamp))
	_, err := w.Write(buf)
	return err
}

// ReadControlPingPayload lê o payload de ControlPing (8B timestamp) após o magic já ter sido lido.
func ReadControlPingPayload(r io.Reader) (int64, error) {
	buf := make([]byte, 8)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, fmt.Errorf("reading control ping payload: %w", err)
	}
	return int64(binary.BigEndian.Uint64(buf)), nil
}

// ReadControlPing lê o frame ControlPing completo (magic + payload).
func ReadControlPing(r io.Reader) (int64, error) {
	buf := make([]byte, 12)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, fmt.Errorf("reading control ping: %w", err)
	}
	if buf[0] != MagicControlPing[0] || buf[1] != MagicControlPing[1] ||
		buf[2] != MagicControlPing[2] || buf[3] != MagicControlPing[3] {
		return 0, fmt.Errorf("%w: expected CPNG, got %q", ErrInvalidMagic, string(buf[0:4]))
	}
	timestamp := int64(binary.BigEndian.Uint64(buf[4:12]))
	return timestamp, nil
}

// WriteControlPong escreve o frame ControlPong (Server → Agent).
func WriteControlPong(w io.Writer, timestamp int64, serverLoad float32, diskFree uint32) error {
	buf := make([]byte, 20) // 4B magic + 8B timestamp + 4B load + 4B disk
	copy(buf[0:4], MagicControlPing[:])
	binary.BigEndian.PutUint64(buf[4:12], uint64(timestamp))
	binary.BigEndian.PutUint32(buf[12:16], math.Float32bits(serverLoad))
	binary.BigEndian.PutUint32(buf[16:20], diskFree)
	_, err := w.Write(buf)
	return err
}

// ReadControlPongPayload lê o payload de ControlPong (16B) após o magic já ter sido lido.
func ReadControlPongPayload(r io.Reader) (*ControlPong, error) {
	buf := make([]byte, 16)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, fmt.Errorf("reading control pong payload: %w", err)
	}
	return &ControlPong{
		Timestamp:  int64(binary.BigEndian.Uint64(buf[0:8])),
		ServerLoad: math.Float32frombits(binary.BigEndian.Uint32(buf[8:12])),
		DiskFree:   binary.BigEndian.Uint32(buf[12:16]),
	}, nil
}

// ReadControlPong lê o frame ControlPong completo (magic + payload).
func ReadControlPong(r io.Reader) (*ControlPong, error) {
	buf := make([]byte, 20)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, fmt.Errorf("reading control pong: %w", err)
	}
	if buf[0] != MagicControlPing[0] || buf[1] != MagicControlPing[1] ||
		buf[2] != MagicControlPing[2] || buf[3] != MagicControlPing[3] {
		return nil, fmt.Errorf("%w: expected CPNG, got %q", ErrInvalidMagic, string(buf[0:4]))
	}
	return &ControlPong{
		Timestamp:  int64(binary.BigEndian.Uint64(buf[4:12])),
		ServerLoad: math.Float32frombits(binary.BigEndian.Uint32(buf[12:16])),
		DiskFree:   binary.BigEndian.Uint32(buf[16:20]),
	}, nil
}

// writeSessionFrame escreve um frame de controle cujo payload é associado a uma sessão.
func writeSessionFrame(w io.Writer, magic [4]byte, sessionID string, payload []byte) error {
	if sessionID == "" {
		return fmt.Errorf("sessionID is required")
	}
	if len(sessionID) > 255 {
		return fmt.Errorf("sessionID too long: %d", len(sessionID))
	}
	buf := make([]byte, 5+len(sessionID)+len(payload))
	copy(buf[:4], magic[:])
	buf[4] = byte(len(sessionID))
	copy(buf[5:], sessionID)
	copy(buf[5+len(sessionID):], payload)
	_, err := w.Write(buf)
	return err
}

// readSessionID lê o identificador que prefixa payloads de controle por sessão.
func readSessionID(r io.Reader) (string, error) {
	var length [1]byte
	if _, err := io.ReadFull(r, length[:]); err != nil {
		return "", fmt.Errorf("reading control session id length: %w", err)
	}
	if length[0] == 0 {
		return "", fmt.Errorf("control session id is empty")
	}
	buf := make([]byte, length[0])
	if _, err := io.ReadFull(r, buf); err != nil {
		return "", fmt.Errorf("reading control session id: %w", err)
	}
	return string(buf), nil
}

// WriteControlRotate escreve o frame ControlRotate (Server → Agent).
func WriteControlRotate(w io.Writer, sessionID string, streamIndex uint8) error {
	return writeSessionFrame(w, MagicControlRotate, sessionID, []byte{streamIndex})
}

// ReadControlRotatePayload lê o payload de ControlRotate após o magic já ter sido lido.
func ReadControlRotatePayload(r io.Reader) (string, uint8, error) {
	sessionID, err := readSessionID(r)
	if err != nil {
		return "", 0, err
	}
	var streamIndex [1]byte
	if _, err := io.ReadFull(r, streamIndex[:]); err != nil {
		return "", 0, fmt.Errorf("reading control rotate stream index: %w", err)
	}
	return sessionID, streamIndex[0], nil
}

// ReadControlRotate lê o frame ControlRotate completo (magic + payload).
func ReadControlRotate(r io.Reader) (*ControlRotate, error) {
	var magic [4]byte
	if _, err := io.ReadFull(r, magic[:]); err != nil {
		return nil, fmt.Errorf("reading control rotate magic: %w", err)
	}
	if magic != MagicControlRotate {
		return nil, fmt.Errorf("%w: expected CROT, got %q", ErrInvalidMagic, string(magic[:]))
	}
	sessionID, streamIndex, err := ReadControlRotatePayload(r)
	if err != nil {
		return nil, err
	}
	return &ControlRotate{SessionID: sessionID, StreamIndex: streamIndex}, nil
}

// WriteControlRotateACK escreve o frame ControlRotateACK (Agent → Server).
func WriteControlRotateACK(w io.Writer, sessionID string, streamIndex uint8) error {
	return writeSessionFrame(w, MagicControlRotateACK, sessionID, []byte{streamIndex})
}

// ReadControlRotateACKPayload lê o payload de ControlRotateACK após o magic já ter sido lido.
func ReadControlRotateACKPayload(r io.Reader) (string, uint8, error) {
	sessionID, err := readSessionID(r)
	if err != nil {
		return "", 0, err
	}
	var streamIndex [1]byte
	if _, err := io.ReadFull(r, streamIndex[:]); err != nil {
		return "", 0, fmt.Errorf("reading control rotate ack stream index: %w", err)
	}
	return sessionID, streamIndex[0], nil
}

// ReadControlRotateACK lê o frame ControlRotateACK completo (magic + payload).
func ReadControlRotateACK(r io.Reader) (*ControlRotateACK, error) {
	var magic [4]byte
	if _, err := io.ReadFull(r, magic[:]); err != nil {
		return nil, fmt.Errorf("reading control rotate ack magic: %w", err)
	}
	if magic != MagicControlRotateACK {
		return nil, fmt.Errorf("%w: expected CRAK, got %q", ErrInvalidMagic, string(magic[:]))
	}
	sessionID, streamIndex, err := ReadControlRotateACKPayload(r)
	if err != nil {
		return nil, err
	}
	return &ControlRotateACK{SessionID: sessionID, StreamIndex: streamIndex}, nil
}

// WriteControlAdmit escreve o frame ControlAdmit (Server → Agent).
func WriteControlAdmit(w io.Writer, slotID uint8) error {
	buf := make([]byte, 5) // 4B magic + 1B slot
	copy(buf[0:4], MagicControlAdmit[:])
	buf[4] = slotID
	_, err := w.Write(buf)
	return err
}

// ReadControlAdmitPayload lê o payload de ControlAdmit (1B) após o magic já ter sido lido.
func ReadControlAdmitPayload(r io.Reader) (uint8, error) {
	buf := make([]byte, 1)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, fmt.Errorf("reading control admit payload: %w", err)
	}
	return buf[0], nil
}

// WriteControlDefer escreve o frame ControlDefer (Server → Agent).
func WriteControlDefer(w io.Writer, waitMinutes uint32) error {
	buf := make([]byte, 8) // 4B magic + 4B wait
	copy(buf[0:4], MagicControlDefer[:])
	binary.BigEndian.PutUint32(buf[4:8], waitMinutes)
	_, err := w.Write(buf)
	return err
}

// ReadControlDeferPayload lê o payload de ControlDefer (4B) após o magic já ter sido lido.
func ReadControlDeferPayload(r io.Reader) (uint32, error) {
	buf := make([]byte, 4)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, fmt.Errorf("reading control defer payload: %w", err)
	}
	return binary.BigEndian.Uint32(buf), nil
}

// WriteControlAbort escreve o frame ControlAbort (Server → Agent).
func WriteControlAbort(w io.Writer, reason uint32) error {
	buf := make([]byte, 8) // 4B magic + 4B reason
	copy(buf[0:4], MagicControlAbort[:])
	binary.BigEndian.PutUint32(buf[4:8], reason)
	_, err := w.Write(buf)
	return err
}

// ReadControlAbortPayload lê o payload de ControlAbort (4B) após o magic já ter sido lido.
func ReadControlAbortPayload(r io.Reader) (uint32, error) {
	buf := make([]byte, 4)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, fmt.Errorf("reading control abort payload: %w", err)
	}
	return binary.BigEndian.Uint32(buf), nil
}

// WriteControlProgress escreve o frame ControlProgress (Agent → Server).
func WriteControlProgress(w io.Writer, sessionID string, totalObjects, objectsSent uint32, walkComplete bool) error {
	payload := make([]byte, 9)
	binary.BigEndian.PutUint32(payload[0:4], totalObjects)
	binary.BigEndian.PutUint32(payload[4:8], objectsSent)
	if walkComplete {
		payload[8] = 1
	}
	return writeSessionFrame(w, MagicControlProgress, sessionID, payload)
}

// ReadControlProgressPayload lê o payload de ControlProgress após o magic já ter sido lido.
func ReadControlProgressPayload(r io.Reader) (*ControlProgress, error) {
	sessionID, err := readSessionID(r)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, 9)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, fmt.Errorf("reading control progress payload: %w", err)
	}
	return &ControlProgress{
		SessionID:    sessionID,
		TotalObjects: binary.BigEndian.Uint32(buf[0:4]),
		ObjectsSent:  binary.BigEndian.Uint32(buf[4:8]),
		WalkComplete: buf[8]&1 != 0,
	}, nil
}

// ReadControlProgress lê o frame ControlProgress completo (magic + payload).
func ReadControlProgress(r io.Reader) (*ControlProgress, error) {
	magic, err := ReadControlMagic(r)
	if err != nil {
		return nil, err
	}
	if magic != MagicControlProgress {
		return nil, fmt.Errorf("%w: expected CPRG, got %q", ErrInvalidMagic, string(magic[:]))
	}
	return ReadControlProgressPayload(r)
}

// WriteControlStatsPayload escreve apenas o payload de stats (16B) sem magic.
// Usado no handshake do control channel para enviar stats iniciais inline.
func WriteControlStatsPayload(w io.Writer, cpu, mem, disk, load float32) error {
	buf := make([]byte, 16)
	binary.BigEndian.PutUint32(buf[0:4], math.Float32bits(cpu))
	binary.BigEndian.PutUint32(buf[4:8], math.Float32bits(mem))
	binary.BigEndian.PutUint32(buf[8:12], math.Float32bits(disk))
	binary.BigEndian.PutUint32(buf[12:16], math.Float32bits(load))
	_, err := w.Write(buf)
	return err
}

// WriteControlStats escreve o frame ControlStats (Agent → Server).
func WriteControlStats(w io.Writer, cpu, mem, disk, load float32) error {
	buf := make([]byte, 20) // 4B magic + 4B*4 floats
	copy(buf[0:4], MagicControlStats[:])
	binary.BigEndian.PutUint32(buf[4:8], math.Float32bits(cpu))
	binary.BigEndian.PutUint32(buf[8:12], math.Float32bits(mem))
	binary.BigEndian.PutUint32(buf[12:16], math.Float32bits(disk))
	binary.BigEndian.PutUint32(buf[16:20], math.Float32bits(load))
	_, err := w.Write(buf)
	return err
}

// ReadControlStatsPayload lê o payload de ControlStats (16B) após o magic já ter sido lido.
func ReadControlStatsPayload(r io.Reader) (*ControlStats, error) {
	buf := make([]byte, 16)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, fmt.Errorf("reading control stats payload: %w", err)
	}
	return &ControlStats{
		CPUPercent:       math.Float32frombits(binary.BigEndian.Uint32(buf[0:4])),
		MemoryPercent:    math.Float32frombits(binary.BigEndian.Uint32(buf[4:8])),
		DiskUsagePercent: math.Float32frombits(binary.BigEndian.Uint32(buf[8:12])),
		LoadAverage:      math.Float32frombits(binary.BigEndian.Uint32(buf[12:16])),
	}, nil
}

// ReadControlStats lê o frame ControlStats completo (magic + payload).
func ReadControlStats(r io.Reader) (*ControlStats, error) {
	buf := make([]byte, 20)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, fmt.Errorf("reading control stats: %w", err)
	}
	if buf[0] != MagicControlStats[0] || buf[1] != MagicControlStats[1] ||
		buf[2] != MagicControlStats[2] || buf[3] != MagicControlStats[3] {
		return nil, fmt.Errorf("%w: expected CSTS, got %q", ErrInvalidMagic, string(buf[0:4]))
	}
	return &ControlStats{
		CPUPercent:       math.Float32frombits(binary.BigEndian.Uint32(buf[4:8])),
		MemoryPercent:    math.Float32frombits(binary.BigEndian.Uint32(buf[8:12])),
		DiskUsagePercent: math.Float32frombits(binary.BigEndian.Uint32(buf[12:16])),
		LoadAverage:      math.Float32frombits(binary.BigEndian.Uint32(buf[16:20])),
	}, nil
}

// WriteControlAutoScaleStats escreve o frame ControlAutoScaleStats (Agent → Server).
func WriteControlAutoScaleStats(w io.Writer, sessionID string, stats *ControlAutoScaleStats) error {
	payload := make([]byte, 16)
	binary.BigEndian.PutUint32(payload[0:4], math.Float32bits(stats.Efficiency))
	binary.BigEndian.PutUint32(payload[4:8], math.Float32bits(stats.ProducerMBs))
	binary.BigEndian.PutUint32(payload[8:12], math.Float32bits(stats.DrainMBs))
	payload[12] = stats.ActiveStreams
	payload[13] = stats.MaxStreams
	payload[14] = stats.State
	payload[15] = stats.ProbeActive
	return writeSessionFrame(w, MagicControlAutoScaleStats, sessionID, payload)
}

// ReadControlAutoScaleStatsPayload lê o payload após o magic já ter sido lido.
func ReadControlAutoScaleStatsPayload(r io.Reader) (*ControlAutoScaleStats, error) {
	sessionID, err := readSessionID(r)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, 16)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, fmt.Errorf("reading auto-scale stats payload: %w", err)
	}
	return &ControlAutoScaleStats{
		SessionID:     sessionID,
		Efficiency:    math.Float32frombits(binary.BigEndian.Uint32(buf[0:4])),
		ProducerMBs:   math.Float32frombits(binary.BigEndian.Uint32(buf[4:8])),
		DrainMBs:      math.Float32frombits(binary.BigEndian.Uint32(buf[8:12])),
		ActiveStreams: buf[12],
		MaxStreams:    buf[13],
		State:         buf[14],
		ProbeActive:   buf[15],
	}, nil
}

// ReadControlAutoScaleStats lê o frame completo (magic + payload).
func ReadControlAutoScaleStats(r io.Reader) (*ControlAutoScaleStats, error) {
	magic, err := ReadControlMagic(r)
	if err != nil {
		return nil, err
	}
	if magic != MagicControlAutoScaleStats {
		return nil, fmt.Errorf("%w: expected CASS, got %q", ErrInvalidMagic, string(magic[:]))
	}
	return ReadControlAutoScaleStatsPayload(r)
}

// WriteControlIngestionDone escreve o frame ControlIngestionDone (Agent → Server).
// Frame: [Magic 4B][SessionIDLen 1B][SessionID ...B]
func WriteControlIngestionDone(w io.Writer, sessionID string) error {
	if len(sessionID) > 255 {
		return fmt.Errorf("sessionID too long for ControlIngestionDone: %d", len(sessionID))
	}
	buf := make([]byte, 4+1+len(sessionID))
	copy(buf[0:4], MagicControlIngestionDone[:])
	buf[4] = byte(len(sessionID))
	copy(buf[5:], sessionID)
	_, err := w.Write(buf)
	return err
}

// ReadControlIngestionDonePayload lê o payload de ControlIngestionDone.
// Retorna o sessionID informado pelo agent.
// O magic já foi lido pelo dispatcher.
func ReadControlIngestionDonePayload(r io.Reader) (sessionID string, err error) {
	var lenBuf [1]byte
	if _, err = io.ReadFull(r, lenBuf[:]); err != nil {
		return "", fmt.Errorf("reading ControlIngestionDone sessionID length: %w", err)
	}
	sid := make([]byte, lenBuf[0])
	if len(sid) > 0 {
		if _, err = io.ReadFull(r, sid); err != nil {
			return "", fmt.Errorf("reading ControlIngestionDone sessionID: %w", err)
		}
	}
	return string(sid), nil
}

// WriteControlSlotPark escreve o frame ControlSlotPark (Agent → Server).
func WriteControlSlotPark(w io.Writer, sessionID string, slotID uint8) error {
	return writeSessionFrame(w, MagicControlSlotPark, sessionID, []byte{slotID})
}

// ReadControlSlotParkPayload lê o payload de ControlSlotPark após o magic já ter sido lido.
func ReadControlSlotParkPayload(r io.Reader) (string, uint8, error) {
	sessionID, err := readSessionID(r)
	if err != nil {
		return "", 0, err
	}
	var slotID [1]byte
	if _, err := io.ReadFull(r, slotID[:]); err != nil {
		return "", 0, fmt.Errorf("reading control slot park id: %w", err)
	}
	return sessionID, slotID[0], nil
}

// WriteControlSlotResume escreve o frame ControlSlotResume (Agent → Server).
func WriteControlSlotResume(w io.Writer, sessionID string, slotID uint8) error {
	return writeSessionFrame(w, MagicControlSlotResume, sessionID, []byte{slotID})
}

// ReadControlSlotResumePayload lê o payload de ControlSlotResume após o magic já ter sido lido.
func ReadControlSlotResumePayload(r io.Reader) (string, uint8, error) {
	sessionID, err := readSessionID(r)
	if err != nil {
		return "", 0, err
	}
	var slotID [1]byte
	if _, err := io.ReadFull(r, slotID[:]); err != nil {
		return "", 0, fmt.Errorf("reading control slot resume id: %w", err)
	}
	return sessionID, slotID[0], nil
}

// MagicControlAssemblyProgress é o magic para frames ControlAssemblyProgress (Server → Agent).
// Informa o agente sobre o progresso da montagem do arquivo final durante finalize.
var MagicControlAssemblyProgress = [4]byte{'C', 'A', 'S', 'P'}

// Assembly progress phase constants.
const (
	AssemblyPhaseReceiving  = byte(0x00)
	AssemblyPhaseAssembling = byte(0x01)
	AssemblyPhaseDone       = byte(0x02)
)

// ControlAssemblyProgress contém informações de progresso da montagem (Server → Agent).
type ControlAssemblyProgress struct {
	TotalChunks     uint32 // total de chunks a montar
	AssembledChunks uint32 // chunks já montados
	Phase           byte   // 0=receiving, 1=assembling, 2=done
}

// WriteControlAssemblyProgress escreve o frame ControlAssemblyProgress (Server → Agent).
// Frame: [Magic 4B][TotalChunks 4B][AssembledChunks 4B][Phase 1B] = 13B
func WriteControlAssemblyProgress(w io.Writer, totalChunks, assembledChunks uint32, phase byte) error {
	buf := make([]byte, 13)
	copy(buf[0:4], MagicControlAssemblyProgress[:])
	binary.BigEndian.PutUint32(buf[4:8], totalChunks)
	binary.BigEndian.PutUint32(buf[8:12], assembledChunks)
	buf[12] = phase
	_, err := w.Write(buf)
	return err
}

// ReadControlAssemblyProgressPayload lê o payload de ControlAssemblyProgress.
// O magic já foi lido pelo dispatcher.
func ReadControlAssemblyProgressPayload(r io.Reader) (*ControlAssemblyProgress, error) {
	var buf [9]byte // TotalChunks(4) + AssembledChunks(4) + Phase(1)
	if _, err := io.ReadFull(r, buf[:]); err != nil {
		return nil, fmt.Errorf("reading ControlAssemblyProgress payload: %w", err)
	}
	return &ControlAssemblyProgress{
		TotalChunks:     binary.BigEndian.Uint32(buf[0:4]),
		AssembledChunks: binary.BigEndian.Uint32(buf[4:8]),
		Phase:           buf[8],
	}, nil
}

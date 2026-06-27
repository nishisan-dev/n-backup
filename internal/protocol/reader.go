// Copyright (c) 2025 Nishisan. All rights reserved.
// Use of this source code is governed by the N-Backup License (Non-Commercial Evaluation)
// that can be found in the LICENSE file.

package protocol

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// maxLineLength é o limite máximo para leitura de linhas delimitadas por '\n'.
// Suficiente para sessionIDs, agent names, storage names (UUID + nomes razoáveis).
const maxLineLength = 1024

// ErrLineTooLong é retornado quando uma linha excede maxLineLength bytes.
var ErrLineTooLong = errors.New("protocol: line too long")

// readLineLimited lê até '\n' com limite de bytes. Retorna a string sem o '\n' final.
func readLineLimited(br *bufio.Reader, max int) (string, error) {
	buf := make([]byte, 0, 128)
	for {
		b, err := br.ReadByte()
		if err != nil {
			return "", err
		}
		if b == '\n' {
			return string(buf), nil
		}
		buf = append(buf, b)
		if len(buf) > max {
			return "", ErrLineTooLong
		}
	}
}

// ReadHandshake lê e valida o frame de handshake (Client → Server).
func ReadHandshake(r io.Reader) (*Handshake, error) {
	// Lê magic
	var magic [4]byte
	if _, err := io.ReadFull(r, magic[:]); err != nil {
		return nil, fmt.Errorf("reading handshake magic: %w", err)
	}
	if magic != MagicHandshake {
		return nil, ErrInvalidMagic
	}

	// Lê version
	var version [1]byte
	if _, err := io.ReadFull(r, version[:]); err != nil {
		return nil, fmt.Errorf("reading handshake version: %w", err)
	}
	// Rejeita apenas versões ESTRITAMENTE mais antigas, alinhando com a política do
	// handshake single-stream (handler_single.go: handshakeVersion < ProtocolVersion).
	// Antes, o exact-match (!=) fazia um client mais novo passar no handshake mas
	// falhar no Resume/ParallelJoin — inconsistência de forward-compat.
	if version[0] < ProtocolVersion {
		return nil, ErrInvalidVersion
	}

	// Lê agent name até '\n'
	br := bufio.NewReader(r)
	name, err := br.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("reading agent name: %w", err)
	}
	name = name[:len(name)-1]

	// Lê storage name até '\n'
	storageName, err := br.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("reading storage name: %w", err)
	}
	storageName = storageName[:len(storageName)-1]

	// Lê backup name até '\n'
	backupName, err := br.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("reading backup name: %w", err)
	}
	backupName = backupName[:len(backupName)-1]

	var clientVersion string
	if version[0] >= 0x03 {
		// Lê client version até '\n'
		ver, err := br.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("reading client version: %w", err)
		}
		clientVersion = ver[:len(ver)-1]
	}

	return &Handshake{
		Version:       version[0],
		AgentName:     name,
		StorageName:   storageName,
		BackupName:    backupName,
		ClientVersion: clientVersion,
	}, nil
}

// ReadACK lê o frame ACK (Server → Client).
// Formato v4: [Status 1B] [Message UTF-8] ['\n'] [SessionID UTF-8] ['\n'] [CompressionMode 1B]
func ReadACK(r io.Reader) (*ACK, error) {
	// Lê status
	var status [1]byte
	if _, err := io.ReadFull(r, status[:]); err != nil {
		return nil, fmt.Errorf("reading ack status: %w", err)
	}

	// Lê message até '\n'
	br := bufio.NewReader(r)
	msg, err := br.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("reading ack message: %w", err)
	}
	msg = msg[:len(msg)-1]

	// Lê sessionID até '\n'
	sessionID, err := br.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("reading ack session id: %w", err)
	}
	sessionID = sessionID[:len(sessionID)-1]

	// Lê compression mode (1 byte) — v4+
	var compMode [1]byte
	if _, err := io.ReadFull(br, compMode[:]); err != nil {
		return nil, fmt.Errorf("reading ack compression mode: %w", err)
	}

	return &ACK{
		Status:          status[0],
		Message:         msg,
		SessionID:       sessionID,
		CompressionMode: compMode[0],
	}, nil
}

// ReadTrailer lê o frame trailer (Client → Server).
func ReadTrailer(r io.Reader) (*Trailer, error) {
	// Lê magic
	var magic [4]byte
	if _, err := io.ReadFull(r, magic[:]); err != nil {
		return nil, fmt.Errorf("reading trailer magic: %w", err)
	}
	if magic != MagicTrailer {
		return nil, ErrInvalidMagic
	}

	// Lê checksum SHA-256
	var checksum [32]byte
	if _, err := io.ReadFull(r, checksum[:]); err != nil {
		return nil, fmt.Errorf("reading trailer checksum: %w", err)
	}

	// Lê size
	var size uint64
	if err := binary.Read(r, binary.BigEndian, &size); err != nil {
		return nil, fmt.Errorf("reading trailer size: %w", err)
	}

	return &Trailer{
		Checksum: checksum,
		Size:     size,
	}, nil
}

// ReadFinalACK lê o frame Final ACK (Server → Client).
func ReadFinalACK(r io.Reader) (*FinalACK, error) {
	var status [1]byte
	if _, err := io.ReadFull(r, status[:]); err != nil {
		return nil, fmt.Errorf("reading final ack: %w", err)
	}
	return &FinalACK{Status: status[0]}, nil
}

// ReadPing lê e valida o frame PING (Client → Server).
func ReadPing(r io.Reader) error {
	var magic [4]byte
	if _, err := io.ReadFull(r, magic[:]); err != nil {
		return fmt.Errorf("reading ping magic: %w", err)
	}
	if magic != MagicPing {
		return ErrInvalidMagic
	}
	return nil
}

// ReadHealthResponse lê a resposta do health check (Server → Client).
func ReadHealthResponse(r io.Reader) (*HealthResponse, error) {
	var status [1]byte
	if _, err := io.ReadFull(r, status[:]); err != nil {
		return nil, fmt.Errorf("reading health status: %w", err)
	}

	var diskFree uint64
	if err := binary.Read(r, binary.BigEndian, &diskFree); err != nil {
		return nil, fmt.Errorf("reading health disk free: %w", err)
	}

	// Lê delimiter '\n'
	var delim [1]byte
	if _, err := io.ReadFull(r, delim[:]); err != nil {
		return nil, fmt.Errorf("reading health delimiter: %w", err)
	}

	return &HealthResponse{
		Status:   status[0],
		DiskFree: diskFree,
	}, nil
}

// ReadResume lê o frame RESUME (Client → Server).
// O magic "RSME" já foi lido pelo dispatcher; lê version + sessionID + agentName + storageName.
func ReadResume(r io.Reader) (*Resume, error) {
	// Lê version
	var version [1]byte
	if _, err := io.ReadFull(r, version[:]); err != nil {
		return nil, fmt.Errorf("reading resume version: %w", err)
	}
	// Rejeita apenas versões ESTRITAMENTE mais antigas, alinhando com a política do
	// handshake single-stream (handler_single.go: handshakeVersion < ProtocolVersion).
	// Antes, o exact-match (!=) fazia um client mais novo passar no handshake mas
	// falhar no Resume/ParallelJoin — inconsistência de forward-compat.
	if version[0] < ProtocolVersion {
		return nil, ErrInvalidVersion
	}

	br := bufio.NewReader(r)

	sessionID, err := readLineLimited(br, maxLineLength)
	if err != nil {
		return nil, fmt.Errorf("reading resume session id: %w", err)
	}

	agentName, err := readLineLimited(br, maxLineLength)
	if err != nil {
		return nil, fmt.Errorf("reading resume agent name: %w", err)
	}

	storageName, err := readLineLimited(br, maxLineLength)
	if err != nil {
		return nil, fmt.Errorf("reading resume storage name: %w", err)
	}

	return &Resume{
		SessionID:   sessionID,
		AgentName:   agentName,
		StorageName: storageName,
	}, nil
}

// ReadSACK lê o frame SACK (Server → Client).
func ReadSACK(r io.Reader) (*SACK, error) {
	var magic [4]byte
	if _, err := io.ReadFull(r, magic[:]); err != nil {
		return nil, fmt.Errorf("reading sack magic: %w", err)
	}
	if magic != MagicSACK {
		return nil, ErrInvalidMagic
	}

	var offset uint64
	if err := binary.Read(r, binary.BigEndian, &offset); err != nil {
		return nil, fmt.Errorf("reading sack offset: %w", err)
	}

	return &SACK{Offset: offset}, nil
}

// ReadResumeACK lê o frame Resume ACK (Server → Client).
func ReadResumeACK(r io.Reader) (*ResumeACK, error) {
	var status [1]byte
	if _, err := io.ReadFull(r, status[:]); err != nil {
		return nil, fmt.Errorf("reading resume ack status: %w", err)
	}

	var lastOffset uint64
	if err := binary.Read(r, binary.BigEndian, &lastOffset); err != nil {
		return nil, fmt.Errorf("reading resume ack offset: %w", err)
	}

	return &ResumeACK{
		Status:     status[0],
		LastOffset: lastOffset,
	}, nil
}

// ReadParallelInit lê a extensão ParallelInit do handshake (Client → Server).
// Formato: [MaxStreams uint8 1B] [ChunkSize uint32 4B]
func ReadParallelInit(r io.Reader) (*ParallelInit, error) {
	var maxStreams [1]byte
	if _, err := io.ReadFull(r, maxStreams[:]); err != nil {
		return nil, fmt.Errorf("reading parallel init max streams: %w", err)
	}

	var chunkSize uint32
	if err := binary.Read(r, binary.BigEndian, &chunkSize); err != nil {
		return nil, fmt.Errorf("reading parallel init chunk size: %w", err)
	}

	return &ParallelInit{
		MaxStreams: maxStreams[0],
		ChunkSize:  chunkSize,
	}, nil
}

// ReadParallelInitACK lê a resposta ao ParallelInit (Server → Client).
// Formato: [Status 1B]
func ReadParallelInitACK(r io.Reader) (*ParallelInitACK, error) {
	var status [1]byte
	if _, err := io.ReadFull(r, status[:]); err != nil {
		return nil, fmt.Errorf("reading parallel init ack: %w", err)
	}

	return &ParallelInitACK{
		Status: status[0],
	}, nil
}

// ReadParallelInitAfterMaxStreams lê o restante do ParallelInit quando o byte
// MaxStreams já foi consumido pelo discriminador de modo (handler.go).
// Lê apenas ChunkSize (4B) e reconstrói o ParallelInit completo.
func ReadParallelInitAfterMaxStreams(r io.Reader, maxStreams uint8) (*ParallelInit, error) {
	var chunkSize uint32
	if err := binary.Read(r, binary.BigEndian, &chunkSize); err != nil {
		return nil, fmt.Errorf("reading parallel init chunk size: %w", err)
	}

	return &ParallelInit{
		MaxStreams: maxStreams,
		ChunkSize:  chunkSize,
	}, nil
}

// ReadParallelJoin lê o frame ParallelJoin (Client → Server).
// O magic "PJIN" já foi lido pelo dispatcher; lê version + sessionID + streamIndex + flags.
func ReadParallelJoin(r io.Reader) (*ParallelJoin, error) {
	// Lê version
	var version [1]byte
	if _, err := io.ReadFull(r, version[:]); err != nil {
		return nil, fmt.Errorf("reading parallel join version: %w", err)
	}
	// Rejeita apenas versões ESTRITAMENTE mais antigas, alinhando com a política do
	// handshake single-stream (handler_single.go: handshakeVersion < ProtocolVersion).
	// Antes, o exact-match (!=) fazia um client mais novo passar no handshake mas
	// falhar no Resume/ParallelJoin — inconsistência de forward-compat.
	if version[0] < ProtocolVersion {
		return nil, ErrInvalidVersion
	}

	// Lê sessionID até '\n'
	br := bufio.NewReader(r)
	sessionID, err := readLineLimited(br, maxLineLength)
	if err != nil {
		return nil, fmt.Errorf("reading parallel join session id: %w", err)
	}

	// Lê streamIndex
	var streamIndex [1]byte
	if _, err := io.ReadFull(br, streamIndex[:]); err != nil {
		return nil, fmt.Errorf("reading parallel join stream index: %w", err)
	}

	// Flags é obrigatório no protocolo atual. Sem um byte de tamanho ou versão
	// distinta, tratá-lo como opcional faria o servidor bloquear esperando um
	// dado que um client legado nunca enviará.
	var flagsBuf [1]byte
	if _, err := io.ReadFull(br, flagsBuf[:]); err != nil {
		return nil, fmt.Errorf("reading parallel join flags: %w", err)
	}

	return &ParallelJoin{
		SessionID:   sessionID,
		StreamIndex: streamIndex[0],
		Flags:       flagsBuf[0],
	}, nil
}

// ReadParallelACK lê a resposta ao ParallelJoin (Server → Client).
// Formato: [Status 1B] [LastOffset uint64 8B]
func ReadParallelACK(r io.Reader) (*ParallelACK, error) {
	var status [1]byte
	if _, err := io.ReadFull(r, status[:]); err != nil {
		return nil, fmt.Errorf("reading parallel ack: %w", err)
	}

	var lastOffset uint64
	if err := binary.Read(r, binary.BigEndian, &lastOffset); err != nil {
		return nil, fmt.Errorf("reading parallel ack offset: %w", err)
	}

	return &ParallelACK{
		Status:     status[0],
		LastOffset: lastOffset,
	}, nil
}

// ReadChunkSACK lê o frame ChunkSACK (Server → Client).
func ReadChunkSACK(r io.Reader) (*ChunkSACK, error) {
	var magic [4]byte
	if _, err := io.ReadFull(r, magic[:]); err != nil {
		return nil, fmt.Errorf("reading chunk sack magic: %w", err)
	}
	if magic != MagicChunkSACK {
		return nil, ErrInvalidMagic
	}

	var streamIndex [1]byte
	if _, err := io.ReadFull(r, streamIndex[:]); err != nil {
		return nil, fmt.Errorf("reading chunk sack stream index: %w", err)
	}

	var chunkSeq uint32
	if err := binary.Read(r, binary.BigEndian, &chunkSeq); err != nil {
		return nil, fmt.Errorf("reading chunk sack chunk seq: %w", err)
	}

	var offset uint64
	if err := binary.Read(r, binary.BigEndian, &offset); err != nil {
		return nil, fmt.Errorf("reading chunk sack offset: %w", err)
	}

	return &ChunkSACK{
		StreamIndex: streamIndex[0],
		ChunkSeq:    chunkSeq,
		Offset:      offset,
	}, nil
}

// ReadChunkHeader lê o header de chunk paralelo (Client → Server).
// Formato: [GlobalSeq uint32 4B] [Length uint32 4B] [SlotID uint8 1B] [CRC32 uint32 4B]
func ReadChunkHeader(r io.Reader) (*ChunkHeader, error) {
	var globalSeq uint32
	if err := binary.Read(r, binary.BigEndian, &globalSeq); err != nil {
		return nil, fmt.Errorf("reading chunk header seq: %w", err)
	}
	var length uint32
	if err := binary.Read(r, binary.BigEndian, &length); err != nil {
		return nil, fmt.Errorf("reading chunk header length: %w", err)
	}
	var slotID [1]byte
	if _, err := io.ReadFull(r, slotID[:]); err != nil {
		return nil, fmt.Errorf("reading chunk header slot id: %w", err)
	}
	var crc32val uint32
	if err := binary.Read(r, binary.BigEndian, &crc32val); err != nil {
		return nil, fmt.Errorf("reading chunk header crc32: %w", err)
	}
	return &ChunkHeader{
		GlobalSeq: globalSeq,
		Length:    length,
		SlotID:    slotID[0],
		CRC32:     crc32val,
	}, nil
}

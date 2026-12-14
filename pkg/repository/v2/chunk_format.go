package v2

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"time"

	"github.com/google/uuid"
	"github.com/klauspost/compress/zstd"
)

// The chunk object (06-offload.md): the chunk table's rows in primary-key order, cut into blocks
// that are each one zstd frame, then the block index as the footer and a fixed trailer.
//
//	block 0 | block 1 | ... | block n-1 | footer | trailer
//
// A record inside a block is the row: tenant_namespace_id int64 | topic_id 16 B | id int64 |
// kind int16 | inserted_at int64 (unix micros) | payload_len uint32 | payload (the framed value,
// as stored). All integers big-endian. The footer is one 40-byte entry per block: the first
// (tenant_namespace_id, topic_id) of the block, then its offset int64, length uint32 and record
// count uint32; it is byte for byte what v2_mark_chunk_uploaded stores in block_index. The trailer
// is footer_len uint32 | block_count uint32 | version uint32 | "HCL1".

const (
	chunkMagic         = "HCL1"
	chunkFormatVersion = 1
	recordFixedLen     = 8 + 16 + 8 + 2 + 8 + 4
	blockEntryLen      = 8 + 16 + 8 + 4 + 4
	trailerLen         = 16
	// footerProbeLen is the suffix a reader fetches when the row has no block index: the trailer
	// and the footer in one GET for chunks of up to 1,600 blocks
	footerProbeLen = 64 << 10
)

// StoredEvent is one event as the log holds it: the row, with the whole framed payload.
type StoredEvent struct {
	TenantNamespaceID int64
	TopicID           uuid.UUID
	ID                int64
	Kind              EventKind
	InsertedAt        time.Time
	Payload           []byte
}

// blockEntry is one footer entry.
type blockEntry struct {
	tenantNamespaceID int64
	topicID           uuid.UUID
	offset            int64
	length            uint32
	count             uint32
}

// compareKey orders (tenant_namespace_id, topic_id) as the primary key does.
func compareKey(ns1 int64, t1 uuid.UUID, ns2 int64, t2 uuid.UUID) int {
	if ns1 != ns2 {
		if ns1 < ns2 {
			return -1
		}

		return 1
	}

	return bytes.Compare(t1[:], t2[:])
}

var (
	zstdEncoder, _ = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1), zstd.WithZeroFrames(true))
	zstdDecoder, _ = zstd.NewReader(nil, zstd.WithDecoderConcurrency(0))
)

// chunkWriter streams records into blocks and writes the object; memory is one uncompressed block
// and its compressed form.
type chunkWriter struct {
	w         io.Writer
	blockSize int
	buf       []byte
	comp      []byte
	first     *blockEntry
	count     uint32
	entries   []blockEntry
	offset    int64
}

func newChunkWriter(w io.Writer, blockSize int) *chunkWriter {
	return &chunkWriter{w: w, blockSize: blockSize, buf: make([]byte, 0, blockSize+recordFixedLen)}
}

// add appends one record (records come in primary-key order) and cuts the block once it crosses
// the block size; a record is never split, so an oversize event is a block of its own.
func (cw *chunkWriter) add(ev StoredEvent) error {
	// an oversize record is a block of its own: it does not join the small records before it
	if recordFixedLen+len(ev.Payload) >= cw.blockSize {
		if err := cw.flush(); err != nil {
			return err
		}
	}

	if cw.first == nil {
		cw.first = &blockEntry{tenantNamespaceID: ev.TenantNamespaceID, topicID: ev.TopicID}
	}

	var fixed [recordFixedLen]byte
	binary.BigEndian.PutUint64(fixed[0:], uint64(ev.TenantNamespaceID)) // nolint:gosec
	copy(fixed[8:], ev.TopicID[:])
	binary.BigEndian.PutUint64(fixed[24:], uint64(ev.ID))                     // nolint:gosec
	binary.BigEndian.PutUint16(fixed[32:], uint16(ev.Kind))                   // nolint:gosec
	binary.BigEndian.PutUint64(fixed[34:], uint64(ev.InsertedAt.UnixMicro())) // nolint:gosec
	binary.BigEndian.PutUint32(fixed[42:], uint32(len(ev.Payload)))           // nolint:gosec

	cw.buf = append(cw.buf, fixed[:]...)
	cw.buf = append(cw.buf, ev.Payload...)
	cw.count++

	if len(cw.buf) >= cw.blockSize {
		return cw.flush()
	}

	return nil
}

func (cw *chunkWriter) flush() error {
	if cw.count == 0 {
		return nil
	}

	cw.comp = zstdEncoder.EncodeAll(cw.buf, cw.comp[:0])

	if _, err := cw.w.Write(cw.comp); err != nil {
		return err
	}

	e := *cw.first
	e.offset, e.length, e.count = cw.offset, uint32(len(cw.comp)), cw.count // nolint:gosec
	cw.entries = append(cw.entries, e)
	cw.offset += int64(len(cw.comp))
	cw.buf, cw.first, cw.count = cw.buf[:0], nil, 0

	return nil
}

// finish writes the last block, the footer and the trailer; it returns the footer (the block index)
// and the object's size.
func (cw *chunkWriter) finish() ([]byte, int64, error) {
	if err := cw.flush(); err != nil {
		return nil, 0, err
	}

	footer := make([]byte, 0, len(cw.entries)*blockEntryLen)

	for _, e := range cw.entries {
		var b [blockEntryLen]byte
		binary.BigEndian.PutUint64(b[0:], uint64(e.tenantNamespaceID)) // nolint:gosec
		copy(b[8:], e.topicID[:])
		binary.BigEndian.PutUint64(b[24:], uint64(e.offset)) // nolint:gosec
		binary.BigEndian.PutUint32(b[32:], e.length)
		binary.BigEndian.PutUint32(b[36:], e.count)
		footer = append(footer, b[:]...)
	}

	var trailer [trailerLen]byte
	binary.BigEndian.PutUint32(trailer[0:], uint32(len(footer)))     // nolint:gosec
	binary.BigEndian.PutUint32(trailer[4:], uint32(len(cw.entries))) // nolint:gosec
	binary.BigEndian.PutUint32(trailer[8:], chunkFormatVersion)
	copy(trailer[12:], chunkMagic)

	if _, err := cw.w.Write(footer); err != nil {
		return nil, 0, err
	}

	if _, err := cw.w.Write(trailer[:]); err != nil {
		return nil, 0, err
	}

	return footer, cw.offset + int64(len(footer)) + trailerLen, nil
}

// parseBlockIndex decodes a footer.
func parseBlockIndex(footer []byte) ([]blockEntry, error) {
	if len(footer)%blockEntryLen != 0 {
		return nil, fmt.Errorf("block index of %d bytes is not a whole number of entries", len(footer))
	}

	entries := make([]blockEntry, 0, len(footer)/blockEntryLen)

	for i := 0; i < len(footer); i += blockEntryLen {
		b := footer[i : i+blockEntryLen]
		var e blockEntry
		e.tenantNamespaceID = int64(binary.BigEndian.Uint64(b[0:])) // nolint:gosec
		copy(e.topicID[:], b[8:24])
		e.offset = int64(binary.BigEndian.Uint64(b[24:])) // nolint:gosec
		e.length = binary.BigEndian.Uint32(b[32:])
		e.count = binary.BigEndian.Uint32(b[36:])
		entries = append(entries, e)
	}

	return entries, nil
}

// footerFromSuffix finds the footer in the object's tail (GetSuffix of footerProbeLen bytes, or
// more); it returns the footer and, when the tail is too short to hold it, how many bytes the
// reader must fetch instead.
func footerFromSuffix(tail []byte) ([]byte, int64, error) {
	if len(tail) < trailerLen {
		return nil, 0, fmt.Errorf("object shorter than its trailer")
	}

	t := tail[len(tail)-trailerLen:]

	if string(t[12:]) != chunkMagic {
		return nil, 0, fmt.Errorf("bad chunk object magic")
	}

	if v := binary.BigEndian.Uint32(t[8:]); v != chunkFormatVersion {
		return nil, 0, fmt.Errorf("unknown chunk object version %d", v)
	}

	footerLen := int(binary.BigEndian.Uint32(t[0:]))

	if footerLen+trailerLen > len(tail) {
		return nil, int64(footerLen + trailerLen), nil
	}

	return tail[len(tail)-trailerLen-footerLen : len(tail)-trailerLen], 0, nil
}

// decodeBlock inflates one block.
func decodeBlock(compressed []byte) ([]byte, error) {
	return zstdDecoder.DecodeAll(compressed, nil)
}

// eachRecord walks a block's records in order; fn returns false to stop.
func eachRecord(block []byte, fn func(ev StoredEvent) bool) error {
	for off := 0; off < len(block); {
		if off+recordFixedLen > len(block) {
			return fmt.Errorf("truncated record at %d", off)
		}

		b := block[off:]
		n := int(binary.BigEndian.Uint32(b[42:]))

		if off+recordFixedLen+n > len(block) {
			return fmt.Errorf("truncated payload at %d", off)
		}

		ev := StoredEvent{
			TenantNamespaceID: int64(binary.BigEndian.Uint64(b[0:])),                        // nolint:gosec
			ID:                int64(binary.BigEndian.Uint64(b[24:])),                       // nolint:gosec
			Kind:              EventKind(binary.BigEndian.Uint16(b[32:])),                   // nolint:gosec
			InsertedAt:        time.UnixMicro(int64(binary.BigEndian.Uint64(b[34:]))).UTC(), // nolint:gosec
			Payload:           b[recordFixedLen : recordFixedLen+n],
		}
		copy(ev.TopicID[:], b[8:24])

		if !fn(ev) {
			return nil
		}

		off += recordFixedLen + n
	}

	return nil
}

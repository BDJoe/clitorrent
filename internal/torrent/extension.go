package torrent

import (
	"errors"
	"time"
)

const MetadataPieceSize = 16384

// metadataTimeout bounds how long we wait for a peer to hand over all of the
// metadata pieces before giving up on that peer.
const metadataTimeout = 60 * time.Second

type MetadataExtensionMessage struct {
	ExtensionMessageID
	MsgType       int
	Piece         int
	MetadataChunk []byte
	TotalSize     int
}

type ExtensionMessageID struct {
	MsgId int
}

// metadataState tracks the in-progress metadata transfer from a single peer.
// All access is guarded by PeerConnection.mx.
type metadataState struct {
	buf       []byte
	done      chan struct{}
	seen      map[int]bool
	completed bool
}

// beginMetadata allocates (or reuses) the metadata buffer for this peer and
// returns the state incoming pieces will be written to.
func (c *PeerConnection) beginMetadata(total int) *metadataState {
	c.mx.Lock()
	defer c.mx.Unlock()
	if c.meta == nil || len(c.meta.buf) != total {
		c.meta = &metadataState{
			buf:  make([]byte, total),
			done: make(chan struct{}),
			seen: make(map[int]bool),
		}
	}
	return c.meta
}

// getMetadata requests all metadata pieces from a peer and waits for them to
// arrive instead of busy-waiting. processExtension signals completion by
// closing state.done; stop aborts the wait when the session is torn down.
func (c *PeerConnection) getMetadata(stop <-chan struct{}) ([]byte, error) {
	id, supported := c.extensionID("ut_metadata")
	if !supported {
		return nil, errors.New("no metadata extension")
	}
	total := c.reportedMetadataSize()
	if total <= 0 {
		return nil, errors.New("peer did not report a metadata size")
	}
	numPieces := (total + MetadataPieceSize - 1) / MetadataPieceSize

	state := c.beginMetadata(total)

	for i := 0; i < numPieces; i++ {
		requestMsg := MetadataExtensionMessage{ExtensionMessageID: ExtensionMessageID{MsgId: id}, MsgType: 0, Piece: i}
		encoded := serializeExtensionMessage(requestMsg)

		if err := sendMessage(c, encoded); err != nil {
			return nil, err
		}
	}

	select {
	case <-state.done:
		return state.buf, nil
	case <-stop:
		return nil, errors.New("session stopped")
	case <-time.After(metadataTimeout):
		return nil, errors.New("timed out waiting for metadata")
	}
}

// processExtension parses an extended message. Handshakes register the
// peer's supported extensions; data messages carry metadata pieces.
func (c *PeerConnection) processExtension(buf []byte) {
	if len(buf) == 0 {
		return
	}
	if buf[0] == 0 { // extended handshake
		msg, err := parseExtensionHandshake(buf[1:])
		if err != nil {
			return
		}
		m := make(map[string]int, len(msg.M))
		for ext, msgId := range msg.M {
			if id, ok := msgId.(int); ok {
				m[ext] = id
			}
		}
		c.setExtensionHandshake(m, msg.MetadataSize)
		return
	}

	msg, err := parseExtensionMessage(buf[1:])
	if err != nil {
		return
	}
	if msg.MsgType != 1 { // only data responses carry metadata
		return
	}

	c.mx.Lock()
	defer c.mx.Unlock()
	if c.meta == nil || c.meta.buf == nil {
		return
	}
	offset := msg.Piece * MetadataPieceSize
	if msg.Piece < 0 || offset >= len(c.meta.buf) {
		return
	}
	chunk := msg.MetadataChunk
	if offset+len(chunk) > len(c.meta.buf) {
		chunk = chunk[:len(c.meta.buf)-offset]
	}
	copy(c.meta.buf[offset:], chunk)

	if c.meta.seen == nil {
		c.meta.seen = make(map[int]bool)
	}
	c.meta.seen[msg.Piece] = true
	if !c.meta.completed {
		numPieces := (len(c.meta.buf) + MetadataPieceSize - 1) / MetadataPieceSize
		// Count distinct pieces so duplicates can't complete the transfer
		// early with pieces missing.
		if len(c.meta.seen) >= numPieces {
			c.meta.completed = true
			close(c.meta.done)
		}
	}
}

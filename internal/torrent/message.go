package torrent

import (
	"encoding/binary"
	"fmt"
	"io"
)

type messageID uint8

const (
	MsgChoke         messageID = 0
	MsgUnchoke       messageID = 1
	MsgInterested    messageID = 2
	MsgNotInterested messageID = 3
	MsgHave          messageID = 4
	MsgBitfield      messageID = 5
	MsgRequest       messageID = 6
	MsgPiece         messageID = 7
	MsgCancel        messageID = 8
	MsgExtended      messageID = 20
)

// Message stores ID and payload of a message
type Message struct {
	ID      messageID
	Payload []byte
}

// formatRequest creates a Request message
func formatRequest(index, begin, length int) *Message {
	payload := make([]byte, 12)
	binary.BigEndian.PutUint32(payload[0:4], uint32(index))
	binary.BigEndian.PutUint32(payload[4:8], uint32(begin))
	binary.BigEndian.PutUint32(payload[8:12], uint32(length))
	return &Message{ID: MsgRequest, Payload: payload}
}

// formatPiece creates a Request message
func formatPiece(index, begin int, buf []byte) *Message {
	payload := make([]byte, 8+len(buf))
	binary.BigEndian.PutUint32(payload[0:4], uint32(index))
	binary.BigEndian.PutUint32(payload[4:8], uint32(begin))
	copy(payload[8:], buf)
	return &Message{ID: MsgPiece, Payload: payload}
}

// formatCancel creates a Cancel message
func formatCancel(index, begin, length int) *Message {
	payload := make([]byte, 12)
	binary.BigEndian.PutUint32(payload[0:4], uint32(index))
	binary.BigEndian.PutUint32(payload[4:8], uint32(begin))
	binary.BigEndian.PutUint32(payload[8:12], uint32(length))
	return &Message{ID: MsgCancel, Payload: payload}
}

func formatBitfield(bitfield Bitfield) *Message {
	return &Message{ID: MsgBitfield, Payload: bitfield}
}

//func formatPiece(index, begin, length int) *Message {
//	payload := make([]byte, 8)
//}

// formatHave creates a Have message
func formatHave(index int) *Message {
	payload := make([]byte, 4)
	binary.BigEndian.PutUint32(payload, uint32(index))
	return &Message{ID: MsgHave, Payload: payload}
}

// parsePieceBlock splits a Piece message into its piece index, byte offset and
// data without copying it into a piece buffer.
func parsePieceBlock(msg *Message) (index, begin int, data []byte, err error) {
	if msg.ID != MsgPiece {
		return 0, 0, nil, fmt.Errorf("Expected Piece (ID %d), got ID %d", MsgPiece, msg.ID)
	}
	if len(msg.Payload) < 8 {
		return 0, 0, nil, fmt.Errorf("Payload too short. %d < 8", len(msg.Payload))
	}
	index = int(binary.BigEndian.Uint32(msg.Payload[0:4]))
	begin = int(binary.BigEndian.Uint32(msg.Payload[4:8]))
	return index, begin, msg.Payload[8:], nil
}

// parsePiece parses a Piece message and copies its payload into a buffer
func parsePiece(index int, buf []byte, msg *Message) (int, error) {
	if msg.ID != MsgPiece {
		return 0, fmt.Errorf("Expected Piece (ID %d), got ID %d", MsgPiece, msg.ID)
	}
	if len(msg.Payload) < 8 {
		return 0, fmt.Errorf("Payload too short. %d < 8", len(msg.Payload))
	}
	parsedIndex := int(binary.BigEndian.Uint32(msg.Payload[0:4]))
	if parsedIndex != index {
		return 0, fmt.Errorf("Expected index %d, got %d", index, parsedIndex)
	}
	begin := int(binary.BigEndian.Uint32(msg.Payload[4:8]))
	if begin >= len(buf) {
		return 0, fmt.Errorf("Begin offset too high. %d >= %d", begin, len(buf))
	}
	data := msg.Payload[8:]
	if begin+len(data) > len(buf) {
		return 0, fmt.Errorf("Data too long [%d] for offset %d with length %d", len(data), begin, len(buf))
	}
	copy(buf[begin:], data)
	return len(data), nil
}

func parseRequest(msg *Message) (int, int, int, error) {
	if msg.ID != MsgRequest {
		return 0, 0, 0, fmt.Errorf("Expected Request (ID %d), got ID %d", MsgRequest, msg.ID)
	}
	if len(msg.Payload) != 12 {
		return 0, 0, 0, fmt.Errorf("expected payload length 12, got length %d", len(msg.Payload))
	}
	index := int(binary.BigEndian.Uint32(msg.Payload[0:4]))
	begin := int(binary.BigEndian.Uint32(msg.Payload[4:8]))
	length := int(binary.BigEndian.Uint32(msg.Payload[8:12]))
	return index, begin, length, nil
}

// parseHave parse a Have message
func parseHave(msg *Message) (int, error) {
	if msg.ID != MsgHave {
		return 0, fmt.Errorf("Expected Have (ID %d), got ID %d", MsgHave, msg.ID)
	}
	if len(msg.Payload) != 4 {
		return 0, fmt.Errorf("Expected payload length 4, got length %d", len(msg.Payload))
	}
	index := int(binary.BigEndian.Uint32(msg.Payload))
	return index, nil
}

// Serialize serializes a message into a buffer of the form
// <length prefix><message ID><payload>
// Interprets 'nil' as a keep-alive message
func (m *Message) Serialize() []byte {
	if m == nil {
		return make([]byte, 4)
	}
	length := uint32(len(m.Payload) + 1) // +1 for id
	buf := make([]byte, 4+length)
	binary.BigEndian.PutUint32(buf[0:4], length)
	buf[4] = byte(m.ID)
	copy(buf[5:], m.Payload)
	return buf
}

func sendMessage(c *PeerConnection, msg []byte) error {
	// Writes come from both the session goroutine (unchoke/have) and the
	// download goroutine (requests); without this lock their messages can
	// interleave on the wire and corrupt the stream.
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	for len(msg) > 0 {
		n, err := c.Conn.Write(msg)
		if err != nil {
			return err
		}
		msg = msg[n:]
	}
	return nil
}

// MaxMessageSize is the largest peer message we are willing to read. Blocks
// are 16 KiB and extension messages are small, so anything beyond this is
// either a protocol error or an attempt to exhaust memory.
const MaxMessageSize = 1 << 20

// readMessage parses a message from a stream. Returns 'nil' on keep-alive message
func readMessage(c *PeerConnection) (*Message, error) {
	lengthBuf := make([]byte, 4)
	_, err := io.ReadFull(c.Conn, lengthBuf)
	if err != nil {
		return nil, fmt.Errorf("Failed to read message length: %v", err)
	}
	length := binary.BigEndian.Uint32(lengthBuf)

	// keep-alive message
	if length == 0 {
		return nil, nil
	}
	if length > MaxMessageSize {
		return nil, fmt.Errorf("Message length %d exceeds maximum", length)
	}

	messageBuf := make([]byte, length)
	_, err = io.ReadFull(c.Conn, messageBuf)
	if err != nil {
		return nil, fmt.Errorf("Failed to read message: %v", err)
	}

	m := Message{
		ID:      messageID(messageBuf[0]),
		Payload: messageBuf[1:],
	}

	return &m, nil
}

func (m *Message) name() string {
	if m == nil {
		return "KeepAlive"
	}
	switch m.ID {
	case MsgChoke:
		return "Choke"
	case MsgUnchoke:
		return "Unchoke"
	case MsgInterested:
		return "Interested"
	case MsgNotInterested:
		return "NotInterested"
	case MsgHave:
		return "Have"
	case MsgBitfield:
		return "Bitfield"
	case MsgRequest:
		return "Request"
	case MsgPiece:
		return "Piece"
	case MsgCancel:
		return "Cancel"
	case MsgExtended:
		return "Extended"
	default:
		return fmt.Sprintf("Unknown#%d", m.ID)
	}
}

func (m *Message) String() string {
	if m == nil {
		return m.name()
	}
	return fmt.Sprintf("%s [%d]", m.name(), len(m.Payload))
}

package torrent

import (
	"bytes"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// maxBlocksInFlight is the buffer size for a peer's block channel. It exceeds
// the maximum request backlog so in-flight blocks are never dropped in normal
// operation.
const maxBlocksInFlight = 16

// A PeerConnection is a TCP connection with a peer
type PeerConnection struct {
	// mx guards peerBitfield and extension/metadata state, which are written
	// on the session goroutine and read on download goroutines.
	mx             sync.Mutex
	Conn           net.Conn
	PeerChoked     bool
	AmInterested   bool
	PeerInterested bool
	peerBitfield   Bitfield

	blockChan    chan *Message // routes piece blocks to the downloading goroutine
	writeMu      sync.Mutex    // serializes writes so messages can't interleave
	amChoked     atomic.Bool
	dead         atomic.Bool
	supported    map[string]int
	metadataSize int
	meta         *metadataState

	InfoHash [20]byte
	PeerID   [20]byte
	Address  Peer
}

type PeerMessage struct {
	peer    *PeerConnection
	message *Message
	// dead marks the final message from a peer listener after the connection
	// failed, as opposed to a keep-alive (nil message, dead false).
	dead bool
}

func (c *PeerConnection) completeHandshake(peerID [20]byte) error {

	req := newHandshake(c.InfoHash, peerID)
	_, err := c.Conn.Write(req.SerializeMagnetHandshake())
	if err != nil {
		return fmt.Errorf("Failed to write handshake: %v", err)
	}
	res, err := readHandshake(c.Conn)
	if err != nil {
		return fmt.Errorf("Failed to read handshake: %v", err)
	}
	if !bytes.Equal(res.InfoHash[:], c.InfoHash[:]) {
		return fmt.Errorf("Expected infohash %x but got %x", res.InfoHash, c.InfoHash)
	}
	if res.HasExtensions {
		m := serializeExtensionHandshake()
		_, err := c.Conn.Write(m)
		if err != nil {
			return err
		}
	}
	c.PeerID = res.PeerID
	return nil
}

//func (c *PeerConnection) completeMagnetHandshake(peerID [20]byte) error {
//	req := newHandshake(c.InfoHash, peerID)
//	_, err := c.Conn.Write(req.SerializeMagnetHandshake())
//	if err != nil {
//		return err
//	}
//
//	res, err := readHandshake(c.Conn)
//	if err != nil {
//		return err
//	}
//	if !bytes.Equal(res.InfoHash[:], c.InfoHash[:]) {
//		return fmt.Errorf("Expected infohash %x but got %x", res.InfoHash, c.InfoHash)
//	}
//
//	if res.HasExtensions {
//		m := serializeExtensionHandshake()
//		_, err := c.Conn.Write(m)
//		if err != nil {
//			return err
//		}
//	}
//	c.PeerID = res.PeerID
//
//	return nil
//}

func (c *PeerConnection) recvBitfield() error {

	msg, err := readMessage(c)
	if err != nil {
		return err
	}
	if msg == nil {
		err := fmt.Errorf("Expected bitfield but got %s", msg)
		return err
	}
	if msg.ID != MsgBitfield {
		err := fmt.Errorf("Expected bitfield but got ID %d", msg.ID)
		return err
	}
	c.setPeerBitfield(msg.Payload)

	return nil
}

// New connects with a peer, completes a handshake, and receives a handshake
// returns an err if any of those fail
func newClient(peer Peer, infoHash [20]byte, peerID [20]byte, bitfield *Bitfield) (*PeerConnection, error) {
	conn, err := net.DialTimeout("tcp", peer.String(), 1*time.Second)
	if err != nil {
		return nil, fmt.Errorf("Failed to connect to peer: %v", err)
	}

	client := PeerConnection{
		Conn:           conn,
		PeerChoked:     true,
		AmInterested:   false,
		PeerInterested: false,
		InfoHash:       infoHash,
		Address:        peer,
		blockChan:      make(chan *Message, maxBlocksInFlight),
	}
	client.amChoked.Store(true)

	err = client.completeHandshake(peerID)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("Failed to complete handshake: %v", err)
	}

	//err = client.recvBitfield()
	//if err != nil {
	//	conn.Close()
	//	return nil, err
	//}
	if HasPieces(*bitfield) {
		err = client.SendBitfield(bitfield)
		if err != nil {
			return nil, fmt.Errorf("Failed to send bitfield: %v", err)
		}
	}

	return &client, nil
}

// New connects with a peer, completes a handshake, and receives a handshake
// returns an err if any of those fail
//func newMagnetClient(peer Peer, peerID, infoHash [20]byte) (*PeerConnection, error) {
//	conn, err := net.DialTimeout("tcp", peer.String(), 3*time.Second)
//	if err != nil {
//		return nil, err
//	}
//	client := PeerConnection{
//		Conn:           conn,
//		AmChoked:       true,
//		PeerChoked:     true,
//		AmInterested:   false,
//		PeerInterested: false,
//		InfoHash:       infoHash,
//		Address:        peer,
//	}
//	err = client.completeMagnetHandshake(peerID)
//	if err != nil {
//		conn.Close()
//		return nil, err
//	}
//
//	//err = client.recvBitfield()
//	//if err != nil {
//	//	conn.Close()
//	//	return nil, err
//	//}
//
//	return &client, nil
//}

// Read reads and consumes a message from the connection
func (c *PeerConnection) Read() (*Message, error) {
	msg, err := readMessage(c)
	if err != nil {
		return nil, err
	}
	return msg, err
}

//// ReadMessages reads and consumes a message from the connection
//func (c *PeerConnection) ReadMessages() error {
//	for {
//		msg, err := readMessage(c)
//		if err != nil {
//			if errors.Is(err, os.ErrDeadlineExceeded) {
//				return nil
//			}
//			fmt.Println("error reading messages:", err)
//			return err
//		}
//		err = c.handleMessage(msg)
//		if err != nil {
//			return err
//		}
//	}
//	return nil
//}

//func (c *PeerConnection) handleMessage(msg *Message) error {
//	if msg == nil { // keep-alive
//		return nil
//	}
//
//	logFile, err := os.OpenFile("app.log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
//	if err != nil {
//		log.Fatalf("Failed to open log file: %v", err)
//	}
//	defer logFile.Close()
//
//	log.SetOutput(logFile)
//	log.SetFlags(log.LstdFlags | log.Lshortfile)
//
//	log.Println("Message Type: ", msg.ID)
//
//	switch msg.ID {
//	case MsgChoke:
//		c.AmChoked = true
//	case MsgUnchoke:
//		c.AmChoked = false
//	case MsgInterested:
//		fmt.Println(msg.String())
//		c.PeerInterested = true
//		c.SendUnchoke()
//	case MsgNotInterested:
//		c.PeerInterested = false
//	case MsgHave:
//		index, err := parseHave(msg)
//		if err != nil {
//			return err
//		}
//		c.PeerBitfield.SetPiece(index)
//	case MsgBitfield:
//		c.PeerBitfield = msg.Payload
//		c.SendInterested()
//	case MsgRequest:
//		fmt.Println(msg.String())
//		err := c.HandleRequest(msg)
//		if err != nil {
//			return err
//		}
//	case MsgExtended:
//		c.processExtension(msg.Payload)
//	case MsgPiece:
//		n, err := parsePiece(c.PieceState.index, c.PieceState.buf, msg)
//		if err != nil {
//			return err
//		}
//		c.PieceState.downloaded += n
//		c.PieceState.backlog--
//
//	default:
//		return fmt.Errorf("unrecognized message ID %d", msg.ID)
//	}
//	return nil
//}

func (c *PeerConnection) HandleExtension(msg *Message) error {
	if msg == nil { // keep-alive
		return nil
	}

	if msg.ID == MsgExtended {
		c.processExtension(msg.Payload)
	}
	return nil
}

// peerListener reads messages from the connection and forwards them to the
// session loop. It exits as soon as the session shuts down instead of leaking
// on a send to a channel nobody reads anymore. The final message marks the
// connection dead so the session can free the peer slot.
func (c *PeerConnection) peerListener(stop <-chan struct{}, msgChan chan PeerMessage) {
	for {
		msg, err := c.Read()
		if err != nil {
			break
		}
		select {
		case msgChan <- PeerMessage{peer: c, message: msg}:
		case <-stop:
			return
		}
	}
	select {
	case msgChan <- PeerMessage{peer: c, dead: true}:
	case <-stop:
	}
}

func (c *PeerConnection) markDead() {
	c.dead.Store(true)
}

func (c *PeerConnection) isDead() bool {
	return c.dead.Load()
}

// AmChoked reports whether the peer is currently choking us. It is set on the
// session goroutine and read on download goroutines, so it is atomic.
func (c *PeerConnection) AmChoked() bool {
	return c.amChoked.Load()
}

func (c *PeerConnection) setAmChoked(v bool) {
	c.amChoked.Store(v)
}

// queueBlock forwards a piece block to the downloading goroutine. If the
// buffer is full (peer sending more than requested), the block is dropped and
// the piece will time out and be retried elsewhere.
func (c *PeerConnection) queueBlock(msg *Message) {
	select {
	case c.blockChan <- msg:
	default:
	}
}

// drainBlocks discards any buffered blocks left over from a previous,
// abandoned piece attempt.
func (c *PeerConnection) drainBlocks() {
	for {
		select {
		case <-c.blockChan:
		default:
			return
		}
	}
}

func (c *PeerConnection) hasPiece(index int) bool {
	c.mx.Lock()
	defer c.mx.Unlock()
	return c.peerBitfield.HasPiece(index)
}

func (c *PeerConnection) setPeerBitfield(bf Bitfield) {
	c.mx.Lock()
	c.peerBitfield = bf
	c.mx.Unlock()
}

func (c *PeerConnection) extensionsKnown() bool {
	c.mx.Lock()
	defer c.mx.Unlock()
	return c.supported != nil
}

func (c *PeerConnection) extensionID(ext string) (int, bool) {
	c.mx.Lock()
	defer c.mx.Unlock()
	id, ok := c.supported[ext]
	return id, ok
}

func (c *PeerConnection) reportedMetadataSize() int {
	c.mx.Lock()
	defer c.mx.Unlock()
	return c.metadataSize
}

func (c *PeerConnection) setExtensionHandshake(m map[string]int, size int) {
	c.mx.Lock()
	defer c.mx.Unlock()
	if c.supported == nil {
		c.supported = make(map[string]int, len(m))
	}
	for ext, id := range m {
		c.supported[ext] = id
	}
	c.metadataSize = size
}

func (c *PeerConnection) SendPiece(msg *Message) error {
	err := sendMessage(c, msg.Serialize())
	return err
}

// SendRequest sends a Request message to the peer
func (c *PeerConnection) SendRequest(index, begin, length int) error {
	req := formatRequest(index, begin, length)
	err := sendMessage(c, req.Serialize())

	return err
}

// SendCancel sends a Cancel message to the peer
func (c *PeerConnection) SendCancel(index, begin, length int) error {
	req := formatCancel(index, begin, length)
	err := sendMessage(c, req.Serialize())

	return err
}

// SendBitfield sends a Request message to the peer
func (c *PeerConnection) SendBitfield(bitfield *Bitfield) error {
	req := formatBitfield(*bitfield)
	err := sendMessage(c, req.Serialize())

	return err
}

// SendInterested sends an AmInterested message to the peer
func (c *PeerConnection) SendInterested() error {
	msg := Message{ID: MsgInterested}
	err := sendMessage(c, msg.Serialize())

	return err
}

// SendNotInterested sends a NotInterested message to the peer
func (c *PeerConnection) SendNotInterested() error {
	msg := Message{ID: MsgNotInterested}
	err := sendMessage(c, msg.Serialize())

	return err
}

// SendUnchoke sends an Unchoke message to the peer
func (c *PeerConnection) SendUnchoke() error {
	msg := Message{ID: MsgUnchoke}
	err := sendMessage(c, msg.Serialize())

	return err
}

// SendChoke sends an Unchoke message to the peer
func (c *PeerConnection) SendChoke() error {
	msg := Message{ID: MsgChoke}
	err := sendMessage(c, msg.Serialize())

	return err
}

// SendHave sends a Have message to the peer
func (c *PeerConnection) SendHave(index int) error {
	msg := formatHave(index)
	err := sendMessage(c, msg.Serialize())

	return err
}

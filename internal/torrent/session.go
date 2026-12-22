package torrent

import (
	"bytes"
	"crypto/rand"
	"crypto/sha1"
	"encoding/binary"
	"fmt"
	"gotorrent/internal/util"
	"io"
	"log"
	"math"
	rand2 "math/rand"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
)

// MaxBlockSize is the largest number of bytes a request can ask for
const MaxBlockSize = 16384

// MaxBackLog is the number of unfulfilled requests a client can have in its pipeline
const MaxBackLog = 5

const MaxConnections = 50

const MaxActivePieces = 32

// pieceTimeout bounds how long a piece download may go without receiving a
// block before the attempt is abandoned and the piece is requeued.
const pieceTimeout = 30 * time.Second

// Session holds data required to download a torrent from a list of peers
type Session struct {
	TrackerInfo
	ConnectedPeers
	Seeders            uint32
	Leechers           uint32
	PeerID             [20]byte
	PieceHashes        [][20]byte
	PieceLength        int
	Length             int
	Name               string
	Files              []TorrentFile
	Path               string
	PiecesDone         map[int]*pieceResult
	PiecesNeeded       []*pieceWork
	Tui                *tea.Program
	TorrentID          int
	closeChan          chan struct{}
	stopOnce           *sync.Once
	stopMu             sync.Mutex
	metadataMu         sync.Mutex
	pendingMetadata    chan struct{}
	haveMetadata       atomic.Bool
	totalPieces        atomic.Int32
	completedPieces    atomic.Int32
	workQueue          chan *pieceWork
	activePieces       chan *pieceWork
	results            chan *pieceResult
	bitfield           Bitfield
	bitfieldMu         sync.Mutex
	messageReceiveChan chan PeerMessage
	addConnectionChan  chan *PeerConnection
	isMagnet           bool
}

type ConnectedPeers struct {
	peers map[string]*PeerConnection
	mx    sync.Mutex
}

type pieceWork struct {
	index  int
	hash   [20]byte
	length int
}

type pieceResult struct {
	index int
	buf   []byte
}

type pieceProgress struct {
	index      int
	buf        []byte
	downloaded int
	backlog    int
}

func newSession(tf TorrentInfo) (*Session, error) {
	var peerID [20]byte
	_, err := rand.Read(peerID[:])
	if err != nil {
		return nil, err
	}

	tracker := TrackerInfo{Announce: tf.Announce, AnnounceList: tf.AnnounceList, InfoHash: tf.InfoHash, Length: tf.Length}

	bf := newBitfield(len(tf.PieceHashes))

	session := Session{
		TrackerInfo: tracker,
		PeerID:      peerID,
		PieceHashes: tf.PieceHashes,
		PieceLength: tf.PieceLength,
		Length:      tf.Length,
		Name:        tf.Name,
		Files:       tf.Files,
		bitfield:    bf,
		PiecesDone:  make(map[int]*pieceResult),
		isMagnet:    false,
	}
	session.haveMetadata.Store(true)
	return &session, nil
}

func newSessionFromMagnet(tf TorrentInfo) (*Session, error) {
	var peerID [20]byte
	_, err := rand.Read(peerID[:])
	if err != nil {
		return nil, err
	}
	track := TrackerInfo{Announce: "", AnnounceList: tf.AnnounceList, InfoHash: tf.InfoHash}
	session := Session{
		TrackerInfo: track,
		PeerID:      peerID,
		Name:        tf.Name,
		PiecesDone:  make(map[int]*pieceResult),
		isMagnet:    true,
	}
	return &session, nil
}

var (
	loggerOnce sync.Once
	appLogger  *log.Logger
)

// appLog returns the shared application logger. The log file is opened once
// instead of on every peer message.
func appLog() *log.Logger {
	loggerOnce.Do(func() {
		f, err := os.OpenFile("app.log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
		if err != nil {
			appLogger = log.New(io.Discard, "", 0)
			return
		}
		appLogger = log.New(f, "", log.LstdFlags|log.Lshortfile)
	})
	return appLogger
}

// attemptDownloadPiece requests the blocks of pw from c and collects them into
// a buffer. It waits on the peer's block channel instead of busy-waiting so a
// waiting downloader costs no CPU. If no block arrives within pieceTimeout the
// attempt fails and the piece goes back on the queue for another peer.
func (s *Session) attemptDownloadPiece(c *PeerConnection, pw *pieceWork, stop <-chan struct{}) ([]byte, error) {
	numBlocks := (pw.length + MaxBlockSize - 1) / MaxBlockSize
	// Track blocks individually: when a peer chokes mid-piece, requests it
	// never answered have to be re-sent, and blocks that still trickle in
	// must not be counted twice.
	received := make([]bool, numBlocks)
	state := pieceProgress{
		index: pw.index,
		buf:   make([]byte, pw.length),
	}

	// Drop anything left over from a previous, abandoned attempt.
	c.drainBlocks()

	sentInterested := false
	lastDownloaded := 0
	lastProgress := time.Now()
	nextBlock := 0

	for state.downloaded < pw.length {
		// Send requests before waiting so an unchoked peer is asked
		// immediately instead of after the first tick.
		if c.AmChoked() {
			if !sentInterested {
				// Send interested once per choke period instead of in a loop.
				if err := c.SendInterested(); err != nil {
					return nil, err
				}
				sentInterested = true
			}
			// The peer dropped our pending requests when it choked; restart
			// the request cursor so missing blocks are asked for again.
			state.backlog = 0
			nextBlock = 0
		} else {
			sentInterested = false
			for state.backlog < MaxBackLog {
				for nextBlock < numBlocks && received[nextBlock] {
					nextBlock++
				}
				if nextBlock >= numBlocks {
					break
				}
				begin := nextBlock * MaxBlockSize
				blockSize := MaxBlockSize
				// Last block might be shorter than the typical block
				if pw.length-begin < blockSize {
					blockSize = pw.length - begin
				}
				if err := c.SendRequest(pw.index, begin, blockSize); err != nil {
					return nil, err
				}
				state.backlog++
				nextBlock++
			}
		}

		select {
		case <-stop:
			return nil, fmt.Errorf("download stopped")
		case msg := <-c.blockChan:
			if msg == nil {
				continue
			}
			index, begin, data, err := parsePieceBlock(msg)
			if err != nil || index != pw.index || begin < 0 || begin >= pw.length || begin+len(data) > pw.length {
				// Stale block from an abandoned attempt.
				continue
			}
			block := begin / MaxBlockSize
			if !received[block] {
				received[block] = true
				copy(state.buf[begin:], data)
				state.downloaded += len(data)
			}
			if state.backlog > 0 {
				state.backlog--
			}
		case <-time.After(time.Second):
			if c.isDead() {
				return nil, fmt.Errorf("peer %s disconnected", c.Address)
			}
		}

		if state.downloaded > lastDownloaded {
			lastDownloaded = state.downloaded
			lastProgress = time.Now()
		}
		if time.Since(lastProgress) > pieceTimeout {
			return nil, fmt.Errorf("timed out downloading piece %d from %s", pw.index, c.Address)
		}
	}

	return state.buf, nil
}

func checkIntegrity(pw *pieceWork, buf []byte) error {
	hash := sha1.Sum(buf)
	if !bytes.Equal(hash[:], pw.hash[:]) {
		return fmt.Errorf("Index %d failed integrity check", pw.index)
	}
	return nil
}

func (s *Session) startPeerConnection(peer Peer, stop <-chan struct{}) {
	bf := s.bitfieldSnapshot()
	conn, err := newClient(peer, s.InfoHash, s.PeerID, bf)
	if err != nil {
		if err.Error() != io.EOF.Error() {
			//s.Tui.Send(util.ErrorMsg{TorrentId: s.TorrentID, Err: err.Error()})
		}

		return
	}
	s.addConnection(conn, stop)
}

func (s *Session) addConnection(conn *PeerConnection, stop <-chan struct{}) {
	select {
	case <-stop:
		conn.Conn.Close()
		return
	default:
	}
	select {
	case s.addConnectionChan <- conn:
	default:
		// Queue full: drop the connection.
		conn.Conn.Close()
	}
}

// handleDownload runs on a per-peer goroutine. It pulls pieces off the active
// queue and downloads them from this peer, parking on channel receives instead
// of spinning, so idle connections cost no CPU.
func (s *Session) handleDownload(conn *PeerConnection, stop <-chan struct{}) {
	defer s.removePeer(conn)

	for {
		if stopped(stop) || conn.isDead() {
			return
		}

		if !s.haveMetadata.Load() {
			if !conn.extensionsKnown() {
				time.Sleep(time.Second)
				continue
			}
			s.initMetadataFromPeer(conn, stop)
			continue
		}
		if s.isComplete() {
			return
		}
		if conn.AmChoked() {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Second):
			}
			continue
		}

		select {
		case <-stop:
			return
		case piece := <-s.activePieces:
			if piece.length <= 0 {
				s.deliverResult(&pieceResult{index: piece.index, buf: []byte{}}, stop)
				continue
			}
			if !conn.hasPiece(piece.index) {
				s.requeuePiece(piece, stop)
				// Don't cycle this piece straight back into a peer that
				// doesn't have it — that would spin between this goroutine
				// and the dispatch loop.
				select {
				case <-stop:
					return
				case <-time.After(20 * time.Millisecond):
				}
				continue
			}

			// Download the piece
			buf, err := s.attemptDownloadPiece(conn, piece, stop)
			if err != nil {
				s.requeuePiece(piece, stop)
				continue
			}

			if err := checkIntegrity(piece, buf); err != nil {
				s.requeuePiece(piece, stop)
				continue
			}

			s.markOwnedPiece(piece.index)
			if !s.deliverResult(&pieceResult{index: piece.index, buf: buf}, stop) {
				return
			}
		}
	}
}

// requeuePiece puts a piece back on the work queue so another peer can
// download it. There is always room in the queue because the piece being
// requeued is not currently buffered anywhere.
func (s *Session) requeuePiece(piece *pieceWork, stop <-chan struct{}) {
	select {
	case s.workQueue <- piece:
	case <-stop:
	}
}

// deliverResult hands a completed piece to the session loop. The results
// channel is buffered to hold every piece, so this only blocks when the
// session is shutting down.
func (s *Session) deliverResult(res *pieceResult, stop <-chan struct{}) bool {
	select {
	case s.results <- res:
		return true
	case <-stop:
		return false
	}
}

func (s *Session) removePeer(conn *PeerConnection) {
	if conn.Conn != nil {
		conn.Conn.Close()
	}
	key := conn.Address.String()
	s.ConnectedPeers.mx.Lock()
	// Only remove this exact connection; a newer run may have connected to
	// the same address already.
	if current, ok := s.ConnectedPeers.peers[key]; ok && current == conn {
		delete(s.ConnectedPeers.peers, key)
	}
	s.ConnectedPeers.mx.Unlock()
}

// initMetadataFromPeer fetches the torrent metadata from a peer over the
// extended metadata protocol. Only one fetch runs at a time; the first peer
// that returns valid metadata wins.
func (s *Session) initMetadataFromPeer(conn *PeerConnection, stop <-chan struct{}) {
	s.metadataMu.Lock()
	defer s.metadataMu.Unlock()

	if s.haveMetadata.Load() {
		return
	}

	metadata, err := conn.getMetadata(stop)
	if err != nil {
		appLog().Printf("metadata from %s failed: %v", conn.Address, err)
		// Don't retry immediately: a peer without the extension would spin.
		select {
		case <-stop:
		case <-time.After(10 * time.Second):
		}
		return
	}
	metadataHash := sha1.Sum(metadata)
	if !bytes.Equal(metadataHash[:], s.InfoHash[:]) {
		// The transfer completed but the data is wrong, so retrying this peer
		// would return instantly (and spin). Stop using it.
		appLog().Printf("metadata from %s does not match infohash", conn.Address)
		conn.markDead()
		return
	}
	info, err := ParseTorrentMagnet(metadata)
	if err != nil {
		appLog().Printf("failed to parse metadata from %s: %v", conn.Address, err)
		conn.markDead()
		return
	}

	s.PieceHashes = info.PieceHashes
	s.PieceLength = info.PieceLength
	s.Files = info.Files
	s.Length = info.Length
	s.replaceBitfield(newBitfield(len(info.PieceHashes)))
	if err := s.initFile(); err != nil {
		appLog().Printf("failed to init files: %v", err)
		conn.markDead()
		return
	}
	if err := s.createCache(); err != nil {
		appLog().Printf("failed to create cache: %v", err)
		conn.markDead()
		return
	}
	// Capture the channel from this run: resetRun may have installed a new one
	// if the session was restarted while we were waiting.
	pending := s.pendingMetadata
	s.haveMetadata.Store(true)
	if pending != nil {
		// Wake the session loop so it builds the work queues exactly once.
		close(pending)
	}
}

func (s *Session) runConnection(conn *PeerConnection, stop <-chan struct{}) {
	if conn.PeerID == s.PeerID {
		conn.Conn.Close()
		return
	}

	s.ConnectedPeers.mx.Lock()
	for _, peer := range s.ConnectedPeers.peers {
		if peer.PeerID == conn.PeerID {
			// Peer with this id is already running
			s.ConnectedPeers.mx.Unlock()
			conn.Conn.Close()
			return
		}
	}

	if len(s.ConnectedPeers.peers) >= MaxConnections {
		// already have enough peer connections
		s.ConnectedPeers.mx.Unlock()
		conn.Conn.Close()
		return
	}
	s.ConnectedPeers.peers[conn.Address.String()] = conn
	s.ConnectedPeers.mx.Unlock()
	go conn.peerListener(stop, s.messageReceiveChan)
	go s.handleDownload(conn, stop)
}

//func (s *Session) handleMessages(c *PeerConnection) {
//	for {
//		msg, err := c.Read()
//		if err != nil {
//			//if err.Error() != io.EOF.Error() {
//			//	s.Tui.Send(util.ErrorMsg{TorrentId: s.TorrentID, Err: err.Error()})
//			//}
//			continue
//		}
//		err = c.handleMessage(msg)
//		if err != nil {
//			continue
//		}
//	}
//}

//func (s *Session) handleSeeding() {
//	err := s.TrackerInfo.sendAnnounce(EventCompleted, s)
//	if err != nil {
//		return
//	}
//	ln, err := net.Listen("tcp", ":6881")
//	defer ln.Close()
//	if err != nil {
//		return
//	}
//	for {
//		select {
//		case <-s.closeChan:
//			ln.Close()
//			return
//		default:
//			conn, err := ln.Accept()
//			if err != nil {
//				conn.Close()
//				continue
//			}
//			client := PeerConnection{
//				Conn:           conn,
//				AmChoked:       true,
//				PeerChoked:     true,
//				AmInterested:   false,
//				PeerInterested: false,
//				InfoHash:       s.InfoHash,
//			}
//			res, err := client.completeHandshake(s.PeerID)
//			if err != nil {
//				conn.Close()
//				continue
//			}
//			client.PeerID = res.PeerID
//
//			err = client.recvBitfield()
//			if err != nil {
//				conn.Close()
//				continue
//			}
//
//			err = client.SendBitfield(&s.bitfield)
//			if err != nil {
//				return
//			}
//
//			go client.peerListener(s.peerMessageChan)
//		}
//	}
//}

func (s *Session) calculateBoundsForPiece(index int) (begin int, end int) {
	begin = index * s.PieceLength
	end = begin + s.PieceLength
	if end > s.Length {
		end = s.Length
	}
	return begin, end
}

func (s *Session) calculatePieceSize(index int) int {
	begin, end := s.calculateBoundsForPiece(index)
	return end - begin
}

func (s *Session) sendHaveToClients(pieceIndex int) {
	for _, client := range s.connectedPeersCopy() {
		client.SendHave(pieceIndex)
	}
}

// disconnectAll closes the connections owned by the current run. Entries are
// only removed if they still point at the same connection, so a concurrently
// restarted run is not clobbered.
func (s *Session) disconnectAll() {
	conns := s.connectedPeersCopy()
	s.ConnectedPeers.mx.Lock()
	for _, conn := range conns {
		key := conn.Address.String()
		if current, ok := s.ConnectedPeers.peers[key]; ok && current == conn {
			delete(s.ConnectedPeers.peers, key)
		}
	}
	s.ConnectedPeers.mx.Unlock()
	for _, conn := range conns {
		conn.Conn.Close()
	}
}

// connectedPeersCopy snapshots the connected peers under the map lock.
func (s *Session) connectedPeersCopy() []*PeerConnection {
	s.ConnectedPeers.mx.Lock()
	defer s.ConnectedPeers.mx.Unlock()
	out := make([]*PeerConnection, 0, len(s.ConnectedPeers.peers))
	for _, conn := range s.ConnectedPeers.peers {
		out = append(out, conn)
	}
	return out
}

func (s *Session) peersCount() int {
	s.ConnectedPeers.mx.Lock()
	defer s.ConnectedPeers.mx.Unlock()
	return len(s.ConnectedPeers.peers)
}

// stopped reports whether the given run's stop channel has been closed.
func stopped(stop <-chan struct{}) bool {
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

func (s *Session) isComplete() bool {
	total := int(s.totalPieces.Load())
	return total > 0 && int(s.completedPieces.Load()) >= total
}

func (s *Session) markOwnedPiece(index int) {
	s.bitfieldMu.Lock()
	s.bitfield.SetPiece(index)
	s.bitfieldMu.Unlock()
}

func (s *Session) replaceBitfield(bf Bitfield) {
	s.bitfieldMu.Lock()
	s.bitfield = bf
	s.bitfieldMu.Unlock()
}

// bitfieldSnapshot returns a copy of our own bitfield so it can be sent to
// peers without racing on writes from download goroutines.
func (s *Session) bitfieldSnapshot() *Bitfield {
	s.bitfieldMu.Lock()
	defer s.bitfieldMu.Unlock()
	bf := make(Bitfield, len(s.bitfield))
	copy(bf, s.bitfield)
	return &bf
}

// markPeerHave records a Have message from a peer. The peer bitfield is
// written on the session goroutine and read on download goroutines, so all
// access is guarded.
func (s *Session) markPeerHave(c *PeerConnection, index int) {
	// Before the metadata is known we don't know how many pieces the torrent
	// has; a Have can't be recorded without a correctly sized bitfield, but a
	// full bitfield message will arrive too.
	if !s.haveMetadata.Load() {
		return
	}
	c.mx.Lock()
	defer c.mx.Unlock()
	if c.peerBitfield == nil {
		c.peerBitfield = newBitfield(len(s.PieceHashes))
	}
	c.peerBitfield.SetPiece(index)
}

func (s *Session) StartSession(program *tea.Program, id int) error {

	program.Send(util.StatusMsg{TorrentId: id, Status: "Connecting to peers"})
	err := GetPeers(&s.TrackerInfo, s.PeerID, EventStarted)
	if err != nil {
		return err
	}

	//if s.isMagnet {
	//	program.Send(util.StatusMsg{TorrentId: id, Status: "Getting Metadata"})
	//	m, err := GetMetadata(s.TrackerInfo.Peers, s.PeerID, s.InfoHash)
	//	if err != nil {
	//		return err
	//	}
	//	s.PieceHashes = m.PieceHashes
	//	s.PieceLength = m.PieceLength
	//	s.Length = m.Length
	//	s.Files = m.Files
	//	err = s.initFile()
	//	if err != nil {
	//		return err
	//	}
	//	err = s.createCache()
	//	if err != nil {
	//		return err
	//	}
	//}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		err = s.RunSession(program, id)
		wg.Done()
	}()
	wg.Wait()
	if err != nil {
		return err
	}

	program.Send(util.StatusMsg{TorrentId: id, Status: "Ready"})
	return nil
}

// StopDownload shuts the session down. Closing closeChan broadcasts to every
// listener (a send would only wake one), and is idempotent via stopOnce.
func (s *Session) StopDownload() {
	s.stopMu.Lock()
	once, ch := s.stopOnce, s.closeChan
	s.stopMu.Unlock()
	if once == nil {
		return
	}
	once.Do(func() { close(ch) })
}

func (s *Session) connectToPeers(stop <-chan struct{}) {
	for {
		if stopped(stop) {
			return
		}
		for _, peer := range s.Peers {
			if stopped(stop) {
				return
			}
			s.ConnectedPeers.mx.Lock()
			_, connected := s.ConnectedPeers.peers[peer.String()]
			full := len(s.ConnectedPeers.peers) >= MaxConnections
			s.ConnectedPeers.mx.Unlock()
			if !full && !connected {
				s.startPeerConnection(peer, stop)
			}
		}
		select {
		case <-stop:
			return
		case <-time.After(5 * time.Minute):
		}
	}
}

// startShutdown semantics: RunSession is the only owner of session teardown.
func (s *Session) resetRun() {
	s.stopMu.Lock()
	s.closeChan = make(chan struct{})
	s.stopOnce = &sync.Once{}
	s.stopMu.Unlock()

	s.ConnectedPeers.mx.Lock()
	s.ConnectedPeers.peers = make(map[string]*PeerConnection)
	s.ConnectedPeers.mx.Unlock()

	// metadataMu also serializes pendingMetadata: a metadata fetch from a
	// previous run may still hold it, so this waits (briefly) until that
	// goroutine has observed its stop channel.
	s.metadataMu.Lock()
	s.messageReceiveChan = make(chan PeerMessage)
	s.addConnectionChan = make(chan *PeerConnection, MaxConnections)
	s.activePieces = make(chan *pieceWork, MaxActivePieces)
	s.workQueue = nil
	s.results = make(chan *pieceResult, 1)
	// Rebuild the pending list so restarting after a stop doesn't duplicate
	// entries.
	s.PiecesNeeded = make([]*pieceWork, 0)
	s.completedPieces.Store(int32(len(s.PiecesDone)))
	if s.haveMetadata.Load() {
		s.pendingMetadata = nil
		s.totalPieces.Store(int32(len(s.PieceHashes)))
	} else {
		s.pendingMetadata = make(chan struct{})
		s.totalPieces.Store(0)
	}
	s.metadataMu.Unlock()
}

// buildQueues creates the work queue and dispatches the pending pieces. Must
// only be called from the session loop goroutine.
func (s *Session) buildQueues() {
	if n := len(s.PieceHashes); n > 1 {
		s.results = make(chan *pieceResult, n)
	}
	s.workQueue = make(chan *pieceWork, len(s.PieceHashes))
	s.totalPieces.Store(int32(len(s.PieceHashes)))
	s.scheduleWork()

	// Peers that connected while metadata was still being fetched were told
	// "not interested" because there were no known pieces yet. Now that the
	// piece list exists, express interest to the peers that have something we
	// need, or they will never unchoke us.
	for _, conn := range s.connectedPeersCopy() {
		if !conn.AmInterested {
			s.setInterested(conn)
		}
	}
}

func (s *Session) RunSession(program *tea.Program, id int) error {
	s.resetRun()
	stop := s.closeChan

	if s.haveMetadata.Load() {
		s.buildQueues()
	}

	if !s.isComplete() {
		go s.connectToPeers(stop)
	}

	sendStatus := func() {
		label := "Downloading"
		if !s.haveMetadata.Load() {
			label = "Getting metadata"
		}
		program.Send(util.StatusMsg{TorrentId: s.TorrentID, Status: fmt.Sprintf("Peers: %d(%d) - %s", s.peersCount(), len(s.Peers), label)})
	}
	sendStatus()

	// Status updates are throttled by a ticker instead of being sent on every
	// loop iteration, which used to flood the UI with thousands of messages.
	statusTicker := time.NewTicker(2 * time.Second)
	defer statusTicker.Stop()

outer:
	for {
		select {
		case <-statusTicker.C:
			sendStatus()
			if s.isComplete() {
				s.StopDownload()
			}

		case conn := <-s.addConnectionChan:
			s.runConnection(conn, stop)

		case piece := <-s.workQueue:
			select {
			case s.activePieces <- piece:
			default:
				// All download slots are busy. Put the piece back (there is
				// always room, see requeuePiece) and idle briefly so this loop
				// keeps draining peer traffic instead of spinning.
				select {
				case s.workQueue <- piece:
				case <-stop:
					break outer
				}
				select {
				case <-stop:
					break outer
				case <-time.After(50 * time.Millisecond):
				}
			}

		case <-s.pendingMetadata:
			s.metadataMu.Lock()
			s.pendingMetadata = nil
			s.metadataMu.Unlock()
			s.buildQueues()

		case msg := <-s.messageReceiveChan:
			if msg.dead {
				// The peer listener stopped on a read error; free the slot so
				// connectToPeers can replace it.
				msg.peer.markDead()
				s.removePeer(msg.peer)
				continue
			}
			// Unrecognized messages are ignored; this used to `break` out of
			// the select only, which had no effect.
			_ = s.handleMessage(msg.message, msg.peer)

		case res := <-s.results:
			begin, _ := s.calculateBoundsForPiece(res.index)
			if err := s.saveFile(res.buf, begin); err != nil {
				program.Send(util.ErrorMsg{TorrentId: id, Err: err.Error()})
			}
			if _, ok := s.PiecesDone[res.index]; !ok {
				s.PiecesDone[res.index] = res
				s.completedPieces.Add(1)
			}
			s.sendHaveToClients(res.index)
			program.Send(util.ProgressMsg{TorrentId: id, Progress: getCompletePercentage(len(s.PiecesDone), len(s.PieceHashes))})
			if s.isComplete() {
				s.StopDownload()
			}

		case <-stop:
			break outer
		}
	}

	// Disconnect everyone; the peer listeners exit via their stop channel.
	s.disconnectAll()
	return nil
}

//func (s *Session) requestPiece(c *PeerConnection) {
//	for piece := range s.activePieces {
//		if c.PeerBitfield.HasPiece(piece.index) {
//			attemptDownloadPiece(c, piece)
//		}
//	}
//}

func (s *Session) handleMessage(msg *Message, c *PeerConnection) error {
	if msg == nil { // keep-alive
		return nil
	}

	switch msg.ID {
	case MsgChoke:
		c.setAmChoked(true)
	case MsgUnchoke:
		c.setAmChoked(false)
	case MsgInterested:
		appLog().Printf("RECEIVED: Message Type: %d Peer : %s", msg.ID, c.Address)
		c.PeerInterested = true
		c.PeerChoked = false
		c.SendUnchoke()
	case MsgNotInterested:
		c.PeerInterested = false
		c.PeerChoked = true
	case MsgHave:
		index, err := parseHave(msg)
		if err != nil {
			return err
		}
		s.markPeerHave(c, index)
		s.setInterested(c)
	case MsgBitfield:
		c.setPeerBitfield(msg.Payload)
		if !s.setInterested(c) {
			c.SendNotInterested()
		}

	case MsgRequest:
		appLog().Printf("RECEIVED: Message Type: %d Peer : %s", msg.ID, c.Address)
		pieceMsg, err := s.formatPieceMessage(msg)
		if err != nil {
			return err
		}
		c.SendPiece(pieceMsg)
	case MsgExtended:
		c.processExtension(msg.Payload)
	case MsgPiece:
		// Blocks are routed to the downloading goroutine via the peer's block
		// channel instead of being written into shared piece state.
		c.queueBlock(msg)
	default:
		return fmt.Errorf("unrecognized message ID %d", msg.ID)
	}
	return nil
}

func (s *Session) setInterested(c *PeerConnection) bool {
	for _, piece := range s.PiecesNeeded {
		if c.hasPiece(piece.index) {
			c.AmInterested = true
			c.SendInterested()
			return true
		}
	}
	return false
}

func (s *Session) formatPieceMessage(msg *Message) (*Message, error) {
	index, begin, length, err := parseRequest(msg)
	if err != nil {
		return nil, err
	}
	parsedIndex := int(binary.BigEndian.Uint32(msg.Payload[0:4]))
	if parsedIndex != index {
		return nil, fmt.Errorf("Expected index %d, got %d", index, parsedIndex)
	}
	if piece, ok := s.PiecesDone[index]; ok {
		if begin >= len(piece.buf) {
			return nil, fmt.Errorf("Begin offset too high. %d >= %d", begin, len(piece.buf))
		}
		data := piece.buf[begin : begin+length]
		if begin+len(data) > len(piece.buf) {
			return nil, fmt.Errorf("Data too long [%d] for offset %d with length %d", len(data), begin, len(piece.buf))
		}
		buf := make([]byte, length)
		copy(buf, data)
		pieceMsg := formatPiece(piece.index, begin, buf)
		return pieceMsg, nil
	}
	return nil, fmt.Errorf("Piece not found for message ID %d", msg.ID)
}

func (s *Session) scheduleWork() {
	for index, hash := range s.PieceHashes {
		if _, ok := s.PiecesDone[index]; !ok {
			length := s.calculatePieceSize(index)
			s.PiecesNeeded = append(s.PiecesNeeded, &pieceWork{index: index, length: length, hash: hash})
		} else {
			s.markOwnedPiece(index)
		}
	}
	rand2.Shuffle(len(s.PiecesNeeded), func(i, j int) {
		s.PiecesNeeded[i], s.PiecesNeeded[j] = s.PiecesNeeded[j], s.PiecesNeeded[i]
	})
	for _, piece := range s.PiecesNeeded {
		s.workQueue <- piece
	}
}

func getCompletePercentage(done int, total int) float64 {
	res := math.Min(float64(done)/float64(total), 0.99)
	if done == total {
		res = 1.0
	}
	return res
}

func (s *Session) getCache(buf []byte) error {
	for index, hash := range s.PieceHashes {
		begin, end := s.calculateBoundsForPiece(index)
		if len(buf) >= end {
			bufHash := sha1.Sum(buf[begin:end])
			if !bytes.Equal(bufHash[:], hash[:]) {
				continue
			}
			s.PiecesDone[index] = &pieceResult{
				index: index,
				buf:   buf[begin:end],
			}
			s.markOwnedPiece(index)
		}
	}
	return nil
}

func (s *Session) initFile() error {
	var buf []byte
	var err error
	if len(s.Files) > 0 {
		buf, err = s.initMultiFile()
		if err != nil {
			return err
		}
	} else {
		buf, err = s.initSingleFile()
		if err != nil {
			return err
		}
	}
	if buf != nil {
		err = s.getCache(buf)
		if err != nil {
			return err
		}
		s.TrackerInfo.Left = s.Length - len(buf)
	}
	return nil
}

func (s *Session) initSingleFile() ([]byte, error) {
	if !util.Exists(s.Path) {
		util.MakeDir(s.Path)
	}
	fullPath := filepath.Join(s.Path, s.Name)

	if !util.Exists(fullPath) {
		file, err := os.Create(fullPath)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		return nil, nil
	}

	fileBuf, err := os.ReadFile(fullPath)
	if err != nil {
		return nil, err
	}
	return fileBuf, err
}

func (s *Session) initMultiFile() ([]byte, error) {
	basePath := filepath.Join(s.Path, s.Name)
	if !util.Exists(basePath) {
		util.MakeDir(basePath)
		var torrentFile TorrentFile
		for _, torrentFile = range s.Files {
			filePath := filepath.Join(torrentFile.Path...)
			d, f := filepath.Split(filePath)
			if !util.Exists(filepath.Join(basePath, d)) {
				util.MakeDir(filepath.Join(basePath, d))
			}
			fullPath := filepath.Join(basePath, d, f)
			file, err := os.Create(fullPath)
			if err != nil {
				return nil, err
			}
			file.Close()
		}
		return nil, nil
	}
	var torrentFile TorrentFile
	var buf []byte
	for _, torrentFile = range s.Files {
		filePath := filepath.Join(torrentFile.Path...)
		d, f := filepath.Split(filePath)
		fullPath := filepath.Join(basePath, d, f)
		if !util.Exists(fullPath) {
			f, err := os.Create(fullPath)
			if err != nil {
				return nil, err
			}
			f.Close()
		}
		file, err := os.ReadFile(fullPath)

		if err != nil {
			return nil, err
		}

		buf = append(buf, file...)
	}
	return buf, nil
}

func (s *Session) saveFile(buf []byte, begin int) error {
	if len(s.Files) > 0 {
		err := s.saveMultiFile(buf, begin)
		if err != nil {
			return err
		}
	} else {
		err := s.saveSingleFile(buf, begin)
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Session) saveSingleFile(buf []byte, begin int) error {
	if !util.Exists(s.Path) {
		util.MakeDir(s.Path)
	}
	fullPath := filepath.Join(s.Path, s.Name)
	var outFile *os.File
	var err error
	if !util.Exists(fullPath) {
		outFile, err = os.Create(fullPath)
		if err != nil {
			return err
		}
	} else {
		outFile, err = os.OpenFile(fullPath, os.O_RDWR, 0666)
		if err != nil {
			return err
		}
	}
	defer outFile.Close()
	_, err = outFile.WriteAt(buf, int64(begin))
	if err != nil {
		return err
	}

	return nil
}

func (s *Session) saveMultiFile(buf []byte, begin int) error {
	bytesWritten := 0
	for len(buf) > 0 {
		startPos := begin + bytesWritten
		bytesToWrite := len(buf)
		lengthCounter := 0
		var torrentFile TorrentFile
		for _, torrentFile = range s.Files {
			fileEnd := lengthCounter + torrentFile.Length
			if startPos < fileEnd {
				if len(buf)+startPos > fileEnd {
					bytesToWrite = fileEnd - startPos
				}
				break
			}
			lengthCounter += torrentFile.Length
		}

		filePath := filepath.Join(torrentFile.Path...)
		d, f := filepath.Split(filePath)
		dir := filepath.Join(s.Path, s.Name, d)
		fullPath := filepath.Join(dir, f)

		if !util.Exists(dir) {
			util.MakeDir(dir)
		}

		var outFile *os.File
		var err error
		if !util.Exists(fullPath) {
			outFile, err = os.Create(fullPath)
			if err != nil {
				return err
			}
		} else {
			outFile, err = os.OpenFile(fullPath, os.O_RDWR, 0666)
			if err != nil {
				return err
			}
		}
		defer outFile.Close()
		_, err = outFile.WriteAt(buf[:bytesToWrite], int64(startPos)-int64(lengthCounter))
		if err != nil {
			return err
		}
		buf = buf[bytesToWrite:]
		bytesWritten += bytesToWrite
	}
	return nil
}

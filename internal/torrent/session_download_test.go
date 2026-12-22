package torrent

import (
	"bytes"
	"encoding/binary"
	"net"
	"testing"
	"time"
)

// fakePeer plays the remote side of a connection: it reads Request messages
// and answers them with Piece messages. A second goroutine decodes incoming
// messages on the client side and feeds blocks into the peer's block channel,
// the same way peerListener does in production.
func fakePeer(t *testing.T, index, length int) *PeerConnection {
	t.Helper()

	client, server := net.Pipe()
	c := &PeerConnection{
		Conn:      client,
		blockChan: make(chan *Message, maxBlocksInFlight),
	}
	c.amChoked.Store(false)
	t.Cleanup(func() {
		client.Close()
		server.Close()
	})

	payload := make([]byte, length)
	for i := range payload {
		payload[i] = byte(i % 251)
	}

	// Client side: decode messages, queue Piece blocks.
	go func() {
		for {
			msg, err := readMessage(c)
			if err != nil {
				return
			}
			if msg != nil && msg.ID == MsgPiece {
				c.blockChan <- msg
			}
		}
	}()

	// Server side: answer requests.
	go func() {
		for {
			lengthBuf := make([]byte, 4)
			if _, err := readFull(server, lengthBuf); err != nil {
				return
			}
			msgLen := binary.BigEndian.Uint32(lengthBuf)
			if msgLen == 0 {
				continue
			}
			body := make([]byte, msgLen)
			if _, err := readFull(server, body); err != nil {
				return
			}
			if messageID(body[0]) != MsgRequest {
				continue
			}
			begin := int(binary.BigEndian.Uint32(body[5:9]))
			blockLen := int(binary.BigEndian.Uint32(body[9:13]))
			if begin+blockLen > len(payload) {
				continue
			}
			piece := formatPiece(index, begin, payload[begin:begin+blockLen])
			if _, err := server.Write(piece.Serialize()); err != nil {
				return
			}
		}
	}()

	return c
}

func readFull(conn net.Conn, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := conn.Read(buf[total:])
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// TestAttemptDownloadPieceAssembles verifies the blocking downloader pulls all
// blocks, terminates, and reassembles the piece correctly.
func TestAttemptDownloadPieceAssembles(t *testing.T) {
	length := MaxBlockSize*2 + 100
	c := fakePeer(t, 7, length)
	s := &Session{}
	stop := make(chan struct{})
	defer close(stop)

	pw := &pieceWork{index: 7, length: length}

	type result struct {
		buf []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		buf, err := s.attemptDownloadPiece(c, pw, stop)
		done <- result{buf, err}
	}()

	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("attemptDownloadPiece failed: %v", res.err)
		}
		if len(res.buf) != length {
			t.Fatalf("expected %d bytes, got %d", length, len(res.buf))
		}
		for i := 0; i < length; i++ {
			if res.buf[i] != byte(i%251) {
				t.Fatalf("byte %d mismatch: got %d", i, res.buf[i])
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("attemptDownloadPiece hung")
	}
}

// TestAttemptDownloadPieceStops verifies a stop request interrupts a download
// that is waiting for blocks.
func TestAttemptDownloadPieceStops(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	c := &PeerConnection{
		Conn:      client,
		blockChan: make(chan *Message, maxBlocksInFlight),
	}
	c.amChoked.Store(true) // choked: the downloader only waits

	s := &Session{}
	stop := make(chan struct{})
	pw := &pieceWork{index: 0, length: MaxBlockSize}

	done := make(chan error, 1)
	go func() {
		_, err := s.attemptDownloadPiece(c, pw, stop)
		done <- err
	}()

	// Drain the Interested messages the downloader may send.
	go func() {
		buf := make([]byte, 64)
		for {
			if _, err := server.Read(buf); err != nil {
				return
			}
		}
	}()

	time.Sleep(50 * time.Millisecond)
	close(stop)

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected an error when stopped mid-piece")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not interrupt attemptDownloadPiece")
	}
}

func TestParsePieceBlock(t *testing.T) {
	msg := formatPiece(3, 16384, []byte("hello"))
	index, begin, data, err := parsePieceBlock(msg)
	if err != nil {
		t.Fatal(err)
	}
	if index != 3 || begin != 16384 || !bytes.Equal(data, []byte("hello")) {
		t.Fatalf("unexpected parse result: %d %d %q", index, begin, data)
	}
}

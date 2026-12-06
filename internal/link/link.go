// Package link carries packets between the front process, which holds the
// callers' connections, and the worker process that serves one caller.
package link

import (
	"bytes"
	"errors"
	"net"
	"os"
	"syscall"
	"time"
)

// Kinds of packet.
const (
	// Message is one message of the caller's channel, in either direction.
	Message byte = iota + 1
	// Ready tells the front that a worker can take a caller.
	Ready
	// Exchange carries a caller's ephemeral key to the front, and back the
	// secret it shares with the enclave's key.
	Exchange
	// Credential carries the Authorization header of a caller's request to
	// the worker.
	Credential
)

// MaxPayload is the longest payload of a packet, that of a channel message.
const MaxPayload = 1<<16 - 1

// Link is one end of a pair. One goroutine at a time may receive.
type Link struct {
	conn   *net.UnixConn
	packet []byte
}

// Pair returns a link and its other end as a file for a child process.
func Pair() (*Link, *os.File, error) {
	ends, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_SEQPACKET|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	far := os.NewFile(uintptr(ends[1]), "link")
	near, err := Open(os.NewFile(uintptr(ends[0]), "link"))
	if err != nil {
		far.Close()
		return nil, nil, err
	}
	return near, far, nil
}

// Open takes over one end of a pair.
func Open(end *os.File) (*Link, error) {
	defer end.Close()
	conn, err := net.FileConn(end)
	if err != nil {
		return nil, err
	}
	packets, isUnix := conn.(*net.UnixConn)
	if !isUnix {
		conn.Close()
		return nil, errors.New("the link is not a Unix socket")
	}
	return &Link{conn: packets, packet: make([]byte, 1+MaxPayload)}, nil
}

func (l *Link) Send(kind byte, payload []byte) error {
	if len(payload) > MaxPayload {
		return errors.New("the packet is too long")
	}
	_, err := l.conn.Write(append([]byte{kind}, payload...))
	return err
}

// Receive returns the next packet, and io.EOF once the other end is closed.
func (l *Link) Receive() (kind byte, payload []byte, err error) {
	size, err := l.conn.Read(l.packet)
	if err != nil {
		return 0, nil, err
	}
	return l.packet[0], bytes.Clone(l.packet[1:size]), nil
}

// SetReadDeadline bounds the wait of Receive.
func (l *Link) SetReadDeadline(deadline time.Time) error {
	return l.conn.SetReadDeadline(deadline)
}

func (l *Link) Close() error {
	return l.conn.Close()
}

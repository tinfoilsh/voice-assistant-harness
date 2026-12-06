package link

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

func pair(t *testing.T) (*Link, *Link) {
	t.Helper()
	near, end, err := Pair()
	if err != nil {
		t.Fatal(err)
	}
	far, err := Open(end)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		near.Close()
		far.Close()
	})
	return near, far
}

func TestPacketsArriveWholeAndInOrder(t *testing.T) {
	near, far := pair(t)
	sent := [][]byte{nil, []byte("one"), bytes.Repeat([]byte{9}, MaxPayload), []byte("last")}
	go func() {
		for index, payload := range sent {
			near.Send(Message+byte(index%2), payload)
		}
	}()
	for index, want := range sent {
		kind, payload, err := far.Receive()
		if err != nil || kind != Message+byte(index%2) || !bytes.Equal(payload, want) {
			t.Fatalf("packet %d arrived as kind %d with %d bytes: %v", index, kind, len(payload), err)
		}
	}
}

func TestLinkRefusesAPacketTooLong(t *testing.T) {
	near, _ := pair(t)
	if near.Send(Message, make([]byte, MaxPayload+1)) == nil {
		t.Fatal("a packet over the limit was sent")
	}
}

func TestReceiveEndsWhenTheOtherEndCloses(t *testing.T) {
	near, far := pair(t)
	near.Send(Ready, nil)
	near.Close()
	if kind, _, err := far.Receive(); err != nil || kind != Ready {
		t.Fatalf("the packet sent before closing arrived as kind %d: %v", kind, err)
	}
	if _, _, err := far.Receive(); !errors.Is(err, io.EOF) {
		t.Fatalf("receiving from a closed link returned %v", err)
	}
}

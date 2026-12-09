package netstack

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"syscall"
	"testing"
	"time"
)

func TestLinkEndpoint(t *testing.T) {
	var delivered [][]byte
	ep := NewLinkEndpoint([6]byte{}, 4, func(frame []byte) {
		delivered = append(delivered, append([]byte(nil), frame...))
	})
	if ep.MAC() != DefaultGuestMAC() {
		t.Fatalf("MAC = %x, want %x", ep.MAC(), DefaultGuestMAC())
	}
	ep.Input([]byte{1, 2, 3})
	got, err := ep.Read(context.Background())
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !bytes.Equal(got, []byte{1, 2, 3}) {
		t.Fatalf("Read = %x, want 010203", got)
	}
	if err := ep.Write([]byte{4, 5, 6}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if len(delivered) != 1 || !bytes.Equal(delivered[0], []byte{4, 5, 6}) {
		t.Fatalf("delivered = %v, want [[4 5 6]]", delivered)
	}
	ep.Close()
	if _, err := ep.Read(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Read after Close = %v, want ErrClosed", err)
	}
	if err := ep.Write([]byte{7}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Write after Close = %v, want ErrClosed", err)
	}
}

// buildGuestTCP builds an Ethernet+IPv4+TCP frame from the guest (10.0.2.15)
// to the gateway (10.0.2.2).
func buildGuestTCP(srcPort, dstPort uint16, seq, ack uint32, flags byte, window uint16, payload []byte) []byte {
	tcpLen := 20 + len(payload)
	f := make([]byte, 34+tcpLen)
	copy(f[0:6], gatewayMAC[:])
	copy(f[6:12], guestHardwareAddr[:])
	binary.BigEndian.PutUint16(f[12:], etherIPv4)
	f[14] = 0x45
	binary.BigEndian.PutUint16(f[16:], uint16(20+tcpLen))
	f[22], f[23] = 64, protoTCP
	binary.BigEndian.PutUint32(f[26:], guestIP)
	binary.BigEndian.PutUint32(f[30:], gatewayIP)
	binary.BigEndian.PutUint16(f[24:], fold(sum16(f[14:34], 0)))

	p := f[34:]
	binary.BigEndian.PutUint16(p[0:], srcPort)
	binary.BigEndian.PutUint16(p[2:], dstPort)
	binary.BigEndian.PutUint32(p[4:], seq)
	binary.BigEndian.PutUint32(p[8:], ack)
	p[12] = 5 << 4
	p[13] = flags
	binary.BigEndian.PutUint16(p[14:], window)
	copy(p[20:], payload)
	binary.BigEndian.PutUint16(p[16:], transportSum(p, guestIP, gatewayIP, protoTCP))
	return f
}

func TestStackDialContextEcho(t *testing.T) {
	frames := make(chan []byte, 64)
	s := New(nil, func(frame []byte) {
		frames <- append([]byte(nil), frame...)
	})
	defer s.Close()

	// Simulated guest TCP echo server on port 8080.
	go func() {
		var guestSeq uint32 = 1000
		var peerSeq uint32
		for f := range frames {
			if len(f) < 54 || binary.BigEndian.Uint16(f[12:]) != etherIPv4 || f[23] != protoTCP {
				continue
			}
			p := f[34:]
			hostPort := binary.BigEndian.Uint16(p[0:])
			guestPort := binary.BigEndian.Uint16(p[2:])
			seq := binary.BigEndian.Uint32(p[4:])
			flags := p[13]
			hdrLen := int(p[12]>>4) * 4
			payload := p[hdrLen:]

			switch {
			case flags&flagSYN != 0 && flags&flagACK == 0:
				peerSeq = seq + 1
				s.Input(buildGuestTCP(guestPort, hostPort, guestSeq, peerSeq, flagSYN|flagACK, 65535, nil))
				guestSeq++
			case len(payload) > 0:
				peerSeq = seq + uint32(len(payload))
				// Echo payload back with ACK.
				s.Input(buildGuestTCP(guestPort, hostPort, guestSeq, peerSeq, flagACK|flagPSH, 65535, payload))
				guestSeq += uint32(len(payload))
			case flags&flagFIN != 0:
				peerSeq = seq + 1
				s.Input(buildGuestTCP(guestPort, hostPort, guestSeq, peerSeq, flagFIN|flagACK, 65535, nil))
				return
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := s.DialContext(ctx, "tcp", "10.0.2.15:8080")
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	defer conn.Close()

	msg := []byte("hello via netstack dial")
	if _, err := conn.Write(msg); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("ReadFull: %v", err)
	}
	if !bytes.Equal(got, msg) {
		t.Fatalf("echo = %q, want %q", got, msg)
	}
}

func TestStackDialContextRefused(t *testing.T) {
	frames := make(chan []byte, 16)
	s := New(nil, func(frame []byte) {
		frames <- append([]byte(nil), frame...)
	})
	defer s.Close()

	go func() {
		for f := range frames {
			if len(f) < 54 || binary.BigEndian.Uint16(f[12:]) != etherIPv4 || f[23] != protoTCP {
				continue
			}
			p := f[34:]
			hostPort := binary.BigEndian.Uint16(p[0:])
			guestPort := binary.BigEndian.Uint16(p[2:])
			seq := binary.BigEndian.Uint32(p[4:])
			s.Input(buildGuestTCP(guestPort, hostPort, 0, seq+1, flagRST|flagACK, 0, nil))
			return
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := s.DialContext(ctx, "tcp", "10.0.2.15:9999")
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("DialContext err = %v, want ECONNREFUSED", err)
	}
}

package proxy

import (
	"encoding/binary"
	"net"
	"testing"
	"time"
)

func handshakePrefix(flags uint32) []byte {
	data := make([]byte, 32)
	binary.LittleEndian.PutUint32(data[0:4], flags)
	return data
}

func TestParseMySQLHandshakeResponseRejectsMalformedPackets(t *testing.T) {
	unterminated := handshakePrefix(0)
	unterminated = append(unterminated, []byte("root")...)

	exactly32 := handshakePrefix(0)

	missingAuthLen := handshakePrefix(clientSecureConnection)
	missingAuthLen = append(missingAuthLen, 'u', 0)

	truncatedAuth := handshakePrefix(clientPluginAuthLenData)
	truncatedAuth = append(truncatedAuth, 'u', 0, 20, 1, 2, 3)

	for name, packet := range map[string][]byte{
		"short":                 make([]byte, 31),
		"no username":           exactly32,
		"unterminated username": unterminated,
		"missing auth length":   missingAuthLen,
		"truncated auth data":   truncatedAuth,
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, _, _, err := parseMySQLHandshakeResponse(packet); err == nil {
				t.Fatalf("expected an error for a malformed handshake response")
			}
		})
	}
}

func TestParseMySQLHandshakeResponseNeverPanics(t *testing.T) {
	// Every prefix of a valid packet, under every auth layout, must return
	// without panicking: these bytes arrive before authentication.
	for _, flags := range []uint32{0, clientSecureConnection, clientPluginAuthLenData, clientConnectWithDB, clientSecureConnection | clientConnectWithDB} {
		full := handshakePrefix(flags)
		full = append(full, []byte("user")...)
		full = append(full, 0, 4, 9, 9, 9, 9)
		full = append(full, []byte("tenantdb")...)
		full = append(full, 0)
		for n := 0; n <= len(full); n++ {
			_, _, _, _, _ = parseMySQLHandshakeResponse(full[:n])
		}
	}
}

func TestParseMySQLHandshakeResponseParsesValidPacket(t *testing.T) {
	flags := clientSecureConnection | clientConnectWithDB
	packet := handshakePrefix(flags)
	packet = append(packet, []byte("alice")...)
	packet = append(packet, 0, 3, 7, 8, 9)
	packet = append(packet, []byte("tenantdb")...)
	packet = append(packet, 0)

	db, user, auth, gotFlags, err := parseMySQLHandshakeResponse(packet)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if db != "tenantdb" || user != "alice" || string(auth) != "\x07\x08\x09" || gotFlags != flags {
		t.Fatalf("unexpected parse result: db=%q user=%q auth=%v flags=%#x", db, user, auth, gotFlags)
	}
}

func TestRecoverConnectionContainsPanic(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer recoverConnection(server, "mysql")
		panic("malformed packet")
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("recoverConnection did not return")
	}

	_ = client.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := client.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected the connection to be closed after a recovered panic")
	}
}

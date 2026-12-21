package proxy

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"
)

func pgBackendMessage(kind byte, body []byte) []byte {
	message := make([]byte, 5, 5+len(body))
	message[0] = kind
	binary.BigEndian.PutUint32(message[1:5], uint32(4+len(body)))
	return append(message, body...)
}

func pgKeyData(key pgCancelKey) []byte {
	body := make([]byte, 8)
	binary.BigEndian.PutUint32(body[0:4], key.processID)
	binary.BigEndian.PutUint32(body[4:8], key.secretKey)
	return pgBackendMessage('K', body)
}

func pgCancelRequest(key pgCancelKey) []byte {
	request := make([]byte, pgCancelRequestLen)
	binary.BigEndian.PutUint32(request[0:4], pgCancelRequestLen)
	binary.BigEndian.PutUint32(request[4:8], pgCancelRequestCode)
	binary.BigEndian.PutUint32(request[8:12], key.processID)
	binary.BigEndian.PutUint32(request[12:16], key.secretKey)
	return request
}

func pgStartupReply(key pgCancelKey) []byte {
	var reply []byte
	reply = append(reply, pgBackendMessage('R', []byte{0, 0, 0, 0})...)
	reply = append(reply, pgBackendMessage('S', []byte("server_version\x0018.3\x00"))...)
	reply = append(reply, pgKeyData(key)...)
	reply = append(reply, pgBackendMessage('Z', []byte{'I'})...)
	return reply
}

func TestRelayPgStartupFindsTheCancelKeyAndForwardsEveryByte(t *testing.T) {
	key := pgCancelKey{processID: 4321, secretKey: 0xDEADBEEF}
	startup := pgStartupReply(key)
	afterReady := pgBackendMessage('T', []byte("row description"))
	backend := bytes.NewReader(append(append([]byte(nil), startup...), afterReady...))

	var client bytes.Buffer
	got, found, err := relayPgStartup(&client, backend)
	if err != nil {
		t.Fatal(err)
	}
	if !found || got != key {
		t.Fatalf("cancel key = %+v (found %v), want %+v", got, found, key)
	}
	if !bytes.Equal(client.Bytes(), startup) {
		t.Fatalf("client received %d bytes, want the %d startup bytes unchanged", client.Len(), len(startup))
	}
	if backend.Len() != len(afterReady) {
		t.Fatalf("relay read past ReadyForQuery: %d bytes left, want %d", backend.Len(), len(afterReady))
	}
}

func TestRelayPgStartupForwardsLargeMessages(t *testing.T) {
	key := pgCancelKey{processID: 7, secretKey: 9}
	var startup []byte
	startup = append(startup, pgBackendMessage('N', bytes.Repeat([]byte{'x'}, pgStartupCoalesceLimit*3))...)
	startup = append(startup, pgKeyData(key)...)
	startup = append(startup, pgBackendMessage('Z', []byte{'I'})...)

	var client bytes.Buffer
	got, found, err := relayPgStartup(&client, bytes.NewReader(startup))
	if err != nil {
		t.Fatal(err)
	}
	if !found || got != key {
		t.Fatalf("cancel key = %+v (found %v), want %+v", got, found, key)
	}
	if !bytes.Equal(client.Bytes(), startup) {
		t.Fatal("large startup message was not forwarded unchanged")
	}
}

func TestRelayPgStartupReportsAFailedLogin(t *testing.T) {
	refused := pgBackendMessage('E', []byte("SFATAL\x00C28P01\x00Mpassword authentication failed\x00\x00"))

	var client bytes.Buffer
	_, found, err := relayPgStartup(&client, bytes.NewReader(refused))
	if err == nil || found {
		t.Fatalf("found %v, err %v; want an error once the backend hangs up", found, err)
	}
	if !bytes.Equal(client.Bytes(), refused) {
		t.Fatal("the backend's error did not reach the client")
	}
}

func TestRelayPgStartupLetsUnknownFramingThrough(t *testing.T) {
	stream := []byte{'?', 0, 0, 0, 1, 'a', 'b', 'c'}
	backend := bytes.NewReader(stream)

	var client bytes.Buffer
	_, found, err := relayPgStartup(&client, backend)
	if err != nil || found {
		t.Fatalf("found %v, err %v; want the relay to step aside", found, err)
	}
	rest, _ := io.ReadAll(backend)
	if !bytes.Equal(append(client.Bytes(), rest...), stream) {
		t.Fatal("bytes were lost when the relay stepped aside")
	}
}

func TestPgCancelRegistryKeepsBackendsSharingAKeyApart(t *testing.T) {
	var registry pgCancelRegistry
	key := pgCancelKey{processID: 100, secretKey: 200}
	registry.add(key, "10.0.0.1:5432")
	registry.add(key, "10.0.0.2:5432")
	registry.remove(key, "10.0.0.1:5432")
	if got := registry.lookup(key); len(got) != 1 || got[0] != "10.0.0.2:5432" {
		t.Fatalf("lookup = %v, want only the remaining backend", got)
	}
	registry.remove(key, "10.0.0.2:5432")
	if got := registry.lookup(key); len(got) != 0 {
		t.Fatalf("lookup = %v after the last session closed", got)
	}
	if len(registry.backends) != 0 {
		t.Fatal("registry kept an entry for a closed session")
	}
}

// fakePgBackend answers sessions with a startup reply for its key and reports
// every CancelRequest it receives.
type fakePgBackend struct {
	listener net.Listener
	cancels  chan []byte
}

func startFakePgBackend(t *testing.T, key pgCancelKey) *fakePgBackend {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	backend := &fakePgBackend{listener: listener, cancels: make(chan []byte, 8)}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				first, err := readPgMessage(conn)
				if err != nil {
					return
				}
				if len(first) == pgCancelRequestLen && binary.BigEndian.Uint32(first[4:8]) == pgCancelRequestCode {
					backend.cancels <- first
					return
				}
				if _, err := conn.Write(pgStartupReply(key)); err != nil {
					return
				}
				_, _ = io.Copy(io.Discard, conn)
			}()
		}
	}()
	return backend
}

func (b *fakePgBackend) addr() string { return b.listener.Addr().String() }

func (b *fakePgBackend) expectCancel(t *testing.T, want []byte) {
	t.Helper()
	select {
	case got := <-b.cancels:
		if !bytes.Equal(got, want) {
			t.Fatalf("backend received %x, want %x", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the cancel request never reached the backend")
	}
}

func (b *fakePgBackend) expectNoCancel(t *testing.T) {
	t.Helper()
	select {
	case got := <-b.cancels:
		t.Fatalf("backend received an unexpected cancel request %x", got)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestPostgresCancelRequestReachesTheBackendOfItsSession(t *testing.T) {
	key := pgCancelKey{processID: 5150, secretKey: 0x0BADF00D}
	backend := startFakePgBackend(t, key)
	other := startFakePgBackend(t, pgCancelKey{processID: 5150, secretKey: 1})
	p := &Proxy{}

	backendConn, err := net.Dial("tcp", backend.addr())
	if err != nil {
		t.Fatal(err)
	}
	startup := make([]byte, 8)
	binary.BigEndian.PutUint32(startup[0:4], 8)
	binary.BigEndian.PutUint32(startup[4:8], pgProtocolV3)
	if _, err := backendConn.Write(startup); err != nil {
		t.Fatal(err)
	}

	client, proxySide := net.Pipe()
	relayed := make(chan struct{})
	go func() {
		p.relayPostgres(proxySide, backendConn, backend.addr())
		close(relayed)
	}()

	ready := make([]byte, len(pgStartupReply(key)))
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(client, ready); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(ready, pgStartupReply(key)) {
		t.Fatal("the client did not receive the backend's startup reply unchanged")
	}

	// The key is registered right after ReadyForQuery has been written to the client.
	deadline := time.Now().Add(5 * time.Second)
	for len(p.pgCancels.lookup(key)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the session's cancel key was never registered")
		}
		time.Sleep(time.Millisecond)
	}

	// Through the public entry point, as a client's second connection would send it.
	cancelClient, cancelProxySide := net.Pipe()
	handled := make(chan struct{})
	go func() {
		p.handlePostgres(cancelProxySide)
		close(handled)
	}()
	if _, err := cancelClient.Write(pgCancelRequest(key)); err != nil {
		t.Fatal(err)
	}
	backend.expectCancel(t, pgCancelRequest(key))
	<-handled
	_ = cancelClient.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := cancelClient.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatalf("cancel connection read %d bytes, err %v; want it closed without a reply", n, err)
	}

	// A wrong secret reaches no database at all.
	p.forwardPgCancel(pgCancelRequest(pgCancelKey{processID: key.processID, secretKey: key.secretKey + 1}))
	backend.expectNoCancel(t)
	other.expectNoCancel(t)

	// Once the session is gone its key is too.
	_ = client.Close()
	select {
	case <-relayed:
	case <-time.After(5 * time.Second):
		t.Fatal("the relay did not finish after the client left")
	}
	if got := p.pgCancels.lookup(key); len(got) != 0 {
		t.Fatalf("key still registered for %v after the session closed", got)
	}
	p.forwardPgCancel(pgCancelRequest(key))
	backend.expectNoCancel(t)
}

func TestPostgresCancelRequestForUnknownSessionIsDropped(t *testing.T) {
	p := &Proxy{}
	client, proxySide := net.Pipe()
	handled := make(chan struct{})
	go func() {
		p.handlePostgres(proxySide)
		close(handled)
	}()
	if _, err := client.Write(pgCancelRequest(pgCancelKey{processID: 1, secretKey: 2})); err != nil {
		t.Fatal(err)
	}
	select {
	case <-handled:
	case <-time.After(5 * time.Second):
		t.Fatal("the proxy kept the cancel connection open")
	}
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := client.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatalf("read %d bytes, err %v; want the connection closed without a reply", n, err)
	}
}

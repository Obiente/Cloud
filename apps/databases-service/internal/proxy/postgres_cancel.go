package proxy

import (
	"encoding/binary"
	"io"
	"net"
	"sync"
	"time"

	"github.com/obiente/cloud/apps/shared/pkg/logger"
)

const (
	pgCancelRequestCode = 80877102
	// A CancelRequest in protocol 3.0: length, request code, process ID, secret key.
	pgCancelRequestLen = 16
	// A BackendKeyData message in protocol 3.0: length, process ID, secret key.
	pgBackendKeyDataLen = 12
	// Startup messages up to this size are forwarded with a single write.
	pgStartupCoalesceLimit = 8 << 10

	pgCancelForwardTimeout = 5 * time.Second
)

// pgCancelKey identifies one backend session. PostgreSQL hands it to the client
// during startup and expects it back in a CancelRequest.
type pgCancelKey struct {
	processID uint32
	secretKey uint32
}

// pgCancelRegistry remembers which backend issued each cancel key.
//
// A client cancels a query by opening a second connection that carries only the
// key, with no database name to route on. Without this table the proxy has no
// way to tell which backend the request is for, and the query keeps running
// after the client has given up on it.
type pgCancelRegistry struct {
	mu       sync.Mutex
	backends map[pgCancelKey][]string
}

func (r *pgCancelRegistry) add(key pgCancelKey, backendAddr string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.backends == nil {
		r.backends = make(map[pgCancelKey][]string)
	}
	r.backends[key] = append(r.backends[key], backendAddr)
}

func (r *pgCancelRegistry) remove(key pgCancelKey, backendAddr string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	addrs := r.backends[key]
	for i, addr := range addrs {
		if addr == backendAddr {
			addrs = append(addrs[:i], addrs[i+1:]...)
			break
		}
	}
	if len(addrs) == 0 {
		delete(r.backends, key)
		return
	}
	r.backends[key] = addrs
}

// lookup returns every backend that issued the key. Two databases can hand out
// the same process ID and secret; each of them only acts on a request that
// matches one of its own sessions.
func (r *pgCancelRegistry) lookup(key pgCancelKey) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.backends[key]...)
}

// relayPgStartup forwards backend messages to the client until the session is
// ready for queries. It calls announce with the cancel key the backend issues
// before that key, and the ReadyForQuery that follows it, reach the client, so
// a cancel request can never arrive ahead of its key being known.
// Every byte read is forwarded, so the caller can continue with a plain copy.
func relayPgStartup(client io.Writer, backend io.Reader, announce func(pgCancelKey)) error {
	header := make([]byte, 5)
	for {
		if _, err := io.ReadFull(backend, header); err != nil {
			return err
		}
		length := binary.BigEndian.Uint32(header[1:5])
		if length < 4 {
			// Not message framing this proxy knows. Stop looking and let the bytes through.
			_, err := client.Write(header)
			return err
		}
		bodyLen := int64(length) - 4
		if bodyLen <= pgStartupCoalesceLimit {
			message := make([]byte, 5+bodyLen)
			copy(message, header)
			if _, err := io.ReadFull(backend, message[5:]); err != nil {
				return err
			}
			if header[0] == 'K' && length == pgBackendKeyDataLen {
				announce(pgCancelKey{
					processID: binary.BigEndian.Uint32(message[5:9]),
					secretKey: binary.BigEndian.Uint32(message[9:13]),
				})
			}
			if _, err := client.Write(message); err != nil {
				return err
			}
		} else {
			if _, err := client.Write(header); err != nil {
				return err
			}
			if _, err := io.CopyN(client, backend, bodyLen); err != nil {
				return err
			}
		}
		if header[0] == 'Z' {
			return nil
		}
	}
}

// relayPostgres forwards a PostgreSQL session in both directions and keeps the
// session's cancel key registered for as long as the backend connection lives.
func (p *Proxy) relayPostgres(client, backend net.Conn, backendAddr string) {
	done := make(chan struct{}, 2)

	go func() {
		_, _ = io.Copy(backend, client)
		closeWrite(backend)
		done <- struct{}{}
	}()

	go func() {
		defer func() { done <- struct{}{} }()
		var keys []pgCancelKey
		defer func() {
			for _, key := range keys {
				p.pgCancels.remove(key, backendAddr)
			}
		}()
		err := relayPgStartup(client, backend, func(key pgCancelKey) {
			p.pgCancels.add(key, backendAddr)
			keys = append(keys, key)
		})
		if err == nil {
			_, _ = io.Copy(client, backend)
		}
		closeWrite(client)
	}()

	<-done
	_ = client.Close()
	_ = backend.Close()
	<-done
}

func closeWrite(conn net.Conn) {
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.CloseWrite()
	}
}

// forwardPgCancel passes a CancelRequest on to the backend that issued its key.
// Requests with a key no live session holds are dropped without contacting any
// database, so guessing keys costs the backends nothing.
func (p *Proxy) forwardPgCancel(request []byte) {
	key := pgCancelKey{
		processID: binary.BigEndian.Uint32(request[8:12]),
		secretKey: binary.BigEndian.Uint32(request[12:16]),
	}
	for _, backendAddr := range p.pgCancels.lookup(key) {
		if err := sendPgCancel(backendAddr, request); err != nil {
			logger.Debug("Failed to forward PostgreSQL cancel request to %s: %v", backendAddr, err)
		}
	}
}

func sendPgCancel(backendAddr string, request []byte) error {
	conn, err := net.DialTimeout("tcp", backendAddr, pgCancelForwardTimeout)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(pgCancelForwardTimeout))
	if _, err := conn.Write(request); err != nil {
		return err
	}
	// The server closes the connection once it has acted on the request.
	_, _ = io.Copy(io.Discard, conn)
	return nil
}

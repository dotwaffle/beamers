package hostsocket

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
)

type peerContextKey struct{}

// peer is the kernel-verified user of one connection.
type peer struct {
	uid uint32
	ok  bool
}

// Server accepts host commands on the socket of one data directory.
type Server struct {
	path     string
	commands Commands
	logger   *slog.Logger
	// allowed reports whether a peer user has host authority.
	allowed func(uid uint32) bool

	mu     sync.Mutex
	server *http.Server
	// listener is the listener of server. Close and Listen close it
	// themselves: see stop.
	listener net.Listener
}

// NewServer returns a Server for the socket of dataDir. It accepts a peer
// whose user is the user of this process, or root.
func NewServer(dataDir string, commands Commands, logger *slog.Logger) *Server {
	serviceUser := uint32(os.Geteuid()) //nolint:gosec // A user ID is never negative on a platform with peer credentials.
	return &Server{
		path:     Path(dataDir),
		commands: commands,
		logger:   logger,
		allowed:  func(uid uint32) bool { return uid == serviceUser || uid == 0 },
	}
}

// Listen creates the socket and serves it until Close. It replaces a socket
// file that an earlier listener left, so the caller must hold the
// installation lock. A second call moves the listener to a new socket file,
// which a Restore needs because it replaces the data directory.
func (server *Server) Listen(ctx context.Context) error {
	if !peerCredentialsSupported {
		return ErrUnsupported
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	_ = server.stop()
	if err := removeStaleSocket(server.path); err != nil {
		return err
	}
	var config net.ListenConfig
	listener, err := config.Listen(ctx, "unix", server.path)
	if err != nil {
		return fmt.Errorf("listen on host socket: %w", err)
	}
	// A listener removes its socket file when it closes. The earlier listener
	// can close after this one exists, and it would then remove the new file,
	// so Close removes the file instead.
	if unixListener, ok := listener.(*net.UnixListener); ok {
		unixListener.SetUnlinkOnClose(false)
	}
	if err = os.Chmod(server.path, 0o600); err != nil {
		return errors.Join(fmt.Errorf("restrict host socket: %w", err), listener.Close())
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+grantPath, server.grant)
	mux.HandleFunc("POST "+recoverPath, server.recover)
	httpServer := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: connectionTimeout,
		ReadTimeout:       connectionTimeout,
		WriteTimeout:      connectionTimeout,
		IdleTimeout:       connectionTimeout,
		MaxHeaderBytes:    maxRequestBytes,
		ConnContext: func(ctx context.Context, connection net.Conn) context.Context {
			uid, ok := peerUser(connection)
			return context.WithValue(ctx, peerContextKey{}, peer{uid: uid, ok: ok})
		},
	}
	server.server = httpServer
	server.listener = listener
	go func() {
		if serveErr := httpServer.Serve(listener); !errors.Is(serveErr, http.ErrServerClosed) {
			server.logger.Error("host socket stopped", "component", "host", "error", serveErr)
		}
	}()
	return nil
}

// Close stops the listener and removes the socket file.
func (server *Server) Close() error {
	server.mu.Lock()
	defer server.mu.Unlock()
	// The socket file stays. This process may no longer hold the
	// installation lock, and then the path can belong to a later service.
	// The next Listen, under the lock, replaces a stale socket file.
	return server.stop()
}

// stop closes the HTTP server and its listener. The caller holds server.mu.
//
// The HTTP server closes only a listener that its Serve call has registered,
// and Serve runs in a goroutine of its own. Without the direct close, a stop
// soon after Listen returns while the socket still accepts connections, and
// a client then gets a reset connection in place of a refused one.
func (server *Server) stop() error {
	if server.server == nil {
		return nil
	}
	err := server.server.Close()
	if closeErr := server.listener.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
		err = errors.Join(err, closeErr)
	}
	server.server = nil
	server.listener = nil
	return err
}

// removeStaleSocket removes a socket file that an earlier listener left. It
// refuses to remove anything that is not a socket.
func removeStaleSocket(path string) error {
	found, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect host socket path: %w", err)
	}
	if found.Mode().Type() != os.ModeSocket {
		return fmt.Errorf("host socket path %s holds a file that is not a socket", path)
	}
	if err = os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale host socket: %w", err)
	}
	return nil
}

// authorize returns the description of the peer user, or refuses the request.
func (server *Server) authorize(response http.ResponseWriter, request *http.Request) (string, bool) {
	found, _ := request.Context().Value(peerContextKey{}).(peer)
	if !found.ok || !server.allowed(found.uid) {
		server.logger.Warn(
			"host command refused: the peer has no host authority",
			"component", "host", "peer_verified", found.ok, "peer_uid", found.uid,
		)
		writeError(response, http.StatusForbidden, "host authority required")
		return "", false
	}
	return UserName(found.uid), true
}

func (server *Server) grant(response http.ResponseWriter, request *http.Request) {
	hostUser, ok := server.authorize(response, request)
	if !ok {
		return
	}
	var input GrantRequest
	if !readRequest(response, request, &input) {
		return
	}
	ctx, cancel := context.WithTimeout(request.Context(), CommandTimeout)
	defer cancel()
	result, err := server.commands.GrantAdministrator(ctx, hostUser, input)
	writeResult(response, result, err)
}

func (server *Server) recover(response http.ResponseWriter, request *http.Request) {
	hostUser, ok := server.authorize(response, request)
	if !ok {
		return
	}
	var input RecoverRequest
	if !readRequest(response, request, &input) {
		return
	}
	ctx, cancel := context.WithTimeout(request.Context(), CommandTimeout)
	defer cancel()
	result, err := server.commands.RecoverAccount(ctx, hostUser, input)
	writeResult(response, result, err)
}

func readRequest(response http.ResponseWriter, request *http.Request, target any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(response, request.Body, maxRequestBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeError(response, http.StatusBadRequest, "invalid host command")
		return false
	}
	// The body is one JSON value. Anything after it is refused, so the size
	// limit covers the whole request.
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(response, http.StatusBadRequest, "invalid host command")
		return false
	}
	return true
}

// writeResult sends the result of a command. The message of a refusal goes to
// a holder of host authority, so it is not reduced.
func writeResult(response http.ResponseWriter, result any, err error) {
	if err != nil {
		status := http.StatusUnprocessableEntity
		if errors.Is(err, ErrUnavailable) {
			status = http.StatusServiceUnavailable
		}
		writeError(response, status, err.Error())
		return
	}
	writeJSON(response, http.StatusOK, result)
}

func writeError(response http.ResponseWriter, status int, message string) {
	writeJSON(response, status, CommandError{Message: message})
}

func writeJSON(response http.ResponseWriter, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		http.Error(response, "encode host command result", http.StatusInternalServerError)
		return
	}
	response.Header().Set("Content-Type", "application/json")
	response.Header().Set("Cache-Control", "no-store")
	response.WriteHeader(status)
	_, _ = response.Write(body)
}

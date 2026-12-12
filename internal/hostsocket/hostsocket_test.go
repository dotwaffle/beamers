package hostsocket

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

type recordingCommands struct {
	hostUser string
	grant    GrantRequest
	recover  RecoverRequest
	err      error
}

func (commands *recordingCommands) GrantAdministrator(
	_ context.Context,
	hostUser string,
	request GrantRequest,
) (GrantResult, error) {
	commands.hostUser, commands.grant = hostUser, request
	return GrantResult{Handle: request.Account, Name: "Grace"}, commands.err
}

func (commands *recordingCommands) RecoverAccount(
	_ context.Context,
	hostUser string,
	request RecoverRequest,
) (RecoverResult, error) {
	commands.hostUser, commands.recover = hostUser, request
	return RecoverResult{
		Token: "setup-token", Handle: request.Account, Created: request.Create,
		ExpiresAt: time.Date(2026, time.December, 12, 10, 15, 0, 0, time.UTC),
	}, commands.err
}

// shortDataDir returns a directory whose socket path fits the limit of a
// Unix-domain socket address, which t.TempDir can exceed.
func shortDataDir(t *testing.T) string {
	t.Helper()
	directory, err := os.MkdirTemp("", "hs") //nolint:usetesting // The path of t.TempDir can exceed the length limit.
	if err != nil {
		t.Fatalf("create data directory: %v", err)
	}
	t.Cleanup(func() {
		if removeErr := os.RemoveAll(directory); removeErr != nil {
			t.Errorf("remove data directory: %v", removeErr)
		}
	})
	return directory
}

func listen(t *testing.T, dataDir string, commands Commands) *Server {
	t.Helper()
	if !peerCredentialsSupported {
		t.Skip("this platform cannot verify the user of a peer")
	}
	server := NewServer(dataDir, commands, slog.New(slog.DiscardHandler))
	err := server.Listen(t.Context())
	if errors.Is(err, syscall.EPERM) {
		t.Skip("this environment forbids Unix-domain sockets")
	}
	if err != nil {
		t.Fatalf("listen on host socket: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := server.Close(); closeErr != nil {
			t.Errorf("close host socket: %v", closeErr)
		}
	})
	return server
}

func TestHostCommandsReachTheServiceWithThePeerUser(t *testing.T) {
	dataDir := shortDataDir(t)
	commands := &recordingCommands{}
	listen(t, dataDir, commands)
	client := NewClient(dataDir)

	granted, err := client.GrantAdministrator(t.Context(), GrantRequest{Account: "grace"})
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	if granted.Handle != "grace" || commands.grant.Account != "grace" {
		t.Fatalf("grant result = %+v, request = %+v", granted, commands.grant)
	}
	if want := UserName(uint32(os.Geteuid())); commands.hostUser != want {
		t.Fatalf("host user = %q, want the kernel-verified peer %q", commands.hostUser, want)
	}
	issued, err := client.RecoverAccount(t.Context(), RecoverRequest{Account: "ada", Create: true})
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if issued.Token != "setup-token" || !issued.Created || !commands.recover.Create {
		t.Fatalf("recover result = %+v, request = %+v", issued, commands.recover)
	}
	info, err := os.Stat(Path(dataDir))
	if err != nil {
		t.Fatalf("stat host socket: %v", err)
	}
	if permissions := info.Mode().Perm(); permissions != 0o600 {
		t.Fatalf("host socket permissions = %o, want 600", permissions)
	}
}

func TestHostSocketRefusesAPeerWithoutHostAuthority(t *testing.T) {
	dataDir := shortDataDir(t)
	commands := &recordingCommands{}
	server := listen(t, dataDir, commands)
	server.allowed = func(uint32) bool { return false }

	_, err := NewClient(dataDir).RecoverAccount(t.Context(), RecoverRequest{Account: "ada"})
	var refusal *CommandError
	if !errors.As(err, &refusal) || !strings.Contains(refusal.Message, "host authority") {
		t.Fatalf("recover error = %v, want a host authority refusal", err)
	}
	if commands.hostUser != "" {
		t.Fatal("a refused peer reached the command")
	}
}

func TestHostSocketReportsARefusedCommand(t *testing.T) {
	dataDir := shortDataDir(t)
	listen(t, dataDir, &recordingCommands{err: errors.New("enabled Account not found")})

	_, err := NewClient(dataDir).GrantAdministrator(t.Context(), GrantRequest{Account: "nobody"})
	var refusal *CommandError
	if !errors.As(err, &refusal) || refusal.Message != "enabled Account not found" {
		t.Fatalf("grant error = %v, want the refusal of the command", err)
	}
}

func TestClientReportsWhenNoServiceListens(t *testing.T) {
	dataDir := shortDataDir(t)
	client := NewClient(dataDir)
	server := listen(t, dataDir, &recordingCommands{})
	if err := os.Remove(Path(dataDir)); err != nil {
		t.Fatalf("remove socket file: %v", err)
	}
	if _, err := client.GrantAdministrator(
		t.Context(), GrantRequest{Account: "grace"},
	); !errors.Is(err, ErrNotServing) {
		t.Fatalf("grant error with no socket file = %v, want %v", err, ErrNotServing)
	}
	if err := server.Listen(t.Context()); err != nil {
		t.Fatalf("listen again: %v", err)
	}
	if err := server.Close(); err != nil {
		t.Fatalf("close host socket: %v", err)
	}
	if _, err := client.GrantAdministrator(
		t.Context(), GrantRequest{Account: "grace"},
	); !errors.Is(err, ErrNotServing) {
		t.Fatalf("grant error after close = %v, want %v", err, ErrNotServing)
	}
}

// TestListenAgainMovesToANewSocketFile proves the step that a Restore needs:
// the data directory is replaced, and the service listens again.
func TestListenAgainMovesToANewSocketFile(t *testing.T) {
	dataDir := shortDataDir(t)
	server := listen(t, dataDir, &recordingCommands{})
	if err := os.Remove(Path(dataDir)); err != nil {
		t.Fatalf("remove socket file: %v", err)
	}
	if err := server.Listen(t.Context()); err != nil {
		t.Fatalf("listen again: %v", err)
	}
	if _, err := NewClient(dataDir).GrantAdministrator(
		t.Context(), GrantRequest{Account: "grace"},
	); err != nil {
		t.Fatalf("grant after listening again: %v", err)
	}
}

func TestListenRefusesAPathThatIsNotASocket(t *testing.T) {
	if !peerCredentialsSupported {
		t.Skip("this platform cannot verify the user of a peer")
	}
	dataDir := shortDataDir(t)
	if err := os.WriteFile(Path(dataDir), []byte("keep"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	server := NewServer(dataDir, &recordingCommands{}, slog.New(slog.DiscardHandler))
	if err := server.Listen(t.Context()); err == nil {
		_ = server.Close()
		t.Fatal("Listen replaced a file that is not a socket")
	}
	if contents, err := os.ReadFile(Path(dataDir)); err != nil || string(contents) != "keep" {
		t.Fatalf("file after a refused Listen = %q, %v", contents, err)
	}
}

// TestCloseKeepsTheSocketOfALaterService proves that a closing service does
// not remove a socket file that it did not create.
func TestCloseKeepsTheSocketOfALaterService(t *testing.T) {
	dataDir := shortDataDir(t)
	first := listen(t, dataDir, &recordingCommands{})
	// A later service replaces the socket file before the first one closes.
	if err := os.Remove(Path(dataDir)); err != nil {
		t.Fatalf("remove socket file: %v", err)
	}
	listen(t, dataDir, &recordingCommands{})
	if err := first.Close(); err != nil {
		t.Fatalf("close the first service: %v", err)
	}
	if _, err := NewClient(dataDir).GrantAdministrator(
		t.Context(), GrantRequest{Account: "grace"},
	); err != nil {
		t.Fatalf("grant on the later service: %v", err)
	}
}

func TestHostSocketRefusesDataAfterTheCommand(t *testing.T) {
	dataDir := shortDataDir(t)
	commands := &recordingCommands{}
	listen(t, dataDir, commands)
	client := NewClient(dataDir)
	request, err := http.NewRequestWithContext(
		t.Context(), http.MethodPost, "http://beamers-host"+grantPath,
		strings.NewReader(`{"account":"grace"}{"account":"ada"}`),
	)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	response, err := client.http.Do(request)
	if err != nil {
		t.Fatalf("send request: %v", err)
	}
	if closeErr := response.Body.Close(); closeErr != nil {
		t.Fatalf("close response: %v", closeErr)
	}
	if response.StatusCode != http.StatusBadRequest || commands.hostUser != "" {
		t.Fatalf("status = %d, command reached = %t, want 400 and no command", response.StatusCode, commands.hostUser != "")
	}
}

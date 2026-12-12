package hostsocket

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"syscall"
)

// Client sends host commands to the service that owns one data directory.
type Client struct {
	path string
	http *http.Client
}

// NewClient returns a Client for the socket of dataDir.
func NewClient(dataDir string) *Client {
	path := Path(dataDir)
	return &Client{
		path: path,
		http: &http.Client{
			Timeout: connectionTimeout,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var dialer net.Dialer
					return dialer.DialContext(ctx, "unix", path)
				},
				DisableKeepAlives: true,
			},
		},
	}
}

// GrantAdministrator asks the service to give Administrator authority to an
// Account.
func (client *Client) GrantAdministrator(ctx context.Context, request GrantRequest) (GrantResult, error) {
	var result GrantResult
	err := client.send(ctx, grantPath, request, &result)
	return result, err
}

// RecoverAccount asks the service for a Host Setup Token.
func (client *Client) RecoverAccount(ctx context.Context, request RecoverRequest) (RecoverResult, error) {
	var result RecoverResult
	err := client.send(ctx, recoverPath, request, &result)
	return result, err
}

func (client *Client) send(ctx context.Context, path string, input, result any) (returnErr error) {
	body, err := json.Marshal(input)
	if err != nil {
		return fmt.Errorf("encode host command: %w", err)
	}
	// The host name is not used: the transport always dials the socket.
	request, err := http.NewRequestWithContext(
		ctx, http.MethodPost, "http://beamers-host"+path, bytes.NewReader(body),
	)
	if err != nil {
		return fmt.Errorf("build host command: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.http.Do(request)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
			return ErrNotServing
		}
		return fmt.Errorf("send host command: %w", err)
	}
	defer func() {
		returnErr = errors.Join(returnErr, response.Body.Close())
	}()
	contents, err := io.ReadAll(io.LimitReader(response.Body, maxRequestBytes))
	if err != nil {
		return fmt.Errorf("read host command result: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		var refusal CommandError
		if decodeErr := json.Unmarshal(contents, &refusal); decodeErr != nil || refusal.Message == "" {
			return fmt.Errorf("host command failed with status %d", response.StatusCode)
		}
		return &refusal
	}
	if err = json.Unmarshal(contents, result); err != nil {
		return fmt.Errorf("decode host command result: %w", err)
	}
	return nil
}

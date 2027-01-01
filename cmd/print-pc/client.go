package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

// Client talks to the print service over HTTPS. Certificate checking is
// always on; ca_file only adds a private CA for tests.
type Client struct {
	baseURL   string
	token     string
	printPCID string
	version   string
	http      *http.Client
}

// NewClient builds an HTTPS-only client from cfg.
func NewClient(cfg Config) (*Client, error) {
	u, err := url.Parse(cfg.ServiceURL)
	if err != nil {
		return nil, errors.New("service_url is not a valid URL")
	}
	if !strings.EqualFold(u.Scheme, "https") || u.Host == "" || u.Hostname() == "" {
		return nil, errors.New("service_url must be an https address with a host")
	}
	if u.User != nil {
		return nil, errors.New("service_url must not include a username or password")
	}
	u.Scheme = "https"
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	u.User = nil

	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.CAFile != "" {
		pem, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read ca_file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("ca_file has no valid certificates")
		}
		tlsConfig.RootCAs = pool
	}

	transport := &http.Transport{
		TLSClientConfig:       tlsConfig,
		MaxIdleConns:          4,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 40 * time.Second,
	}
	return &Client{
		baseURL:   u.String(),
		token:     cfg.Token,
		printPCID: cfg.PrintPCID,
		version:   programVersion,
		http: &http.Client{
			Transport:     transport,
			CheckRedirect: checkSameHostHTTPS,
		},
	}, nil
}

// checkSameHostHTTPS refuses redirects that would send the bearer token to a
// different host or over plain HTTP.
func checkSameHostHTTPS(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	if !strings.EqualFold(req.URL.Scheme, "https") {
		return errors.New("refused a redirect to a non-https address")
	}
	if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
		return errors.New("refused a redirect to a different host")
	}
	return nil
}

// Close releases idle connections.
func (c *Client) Close() {
	c.http.CloseIdleConnections()
}

// Claim asks for the next job. It returns nil, nil when the service answers
// 204 No Content.
func (c *Client) Claim(ctx context.Context, waitSeconds int) (*protocol.Job, error) {
	timeout := time.Duration(waitSeconds)*time.Second + 20*time.Second
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req := protocol.ClaimRequest{PrintPC: c.printPCID, WaitSeconds: waitSeconds}
	var job protocol.Job
	status, err := c.do(ctx, "/print-pc/v1/claim", req, &job)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNoContent {
		return nil, nil
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("claim returned status %d", status)
	}
	if job.JobID == "" {
		return nil, errors.New("claim returned a job without an id")
	}
	return &job, nil
}

// DownloadFile streams the claimed job's PDF into dst. The bearer token is
// sent in the Authorization header and never in the URL or an error message.
func (c *Client) DownloadFile(ctx context.Context, jobID string, dst io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.baseURL+"/print-pc/v1/jobs/"+url.PathEscape(jobID)+"/file", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/pdf")

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return apiError(resp.StatusCode, body)
	}
	if _, err := io.Copy(dst, resp.Body); err != nil {
		return fmt.Errorf("download file: %w", err)
	}
	return nil
}

// JobState asks the service for the current state of a job this print PC was
// offered. It is the answer to "what happened" after a lost connection.
func (c *Client) JobState(ctx context.Context, jobID string) (protocol.State, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.baseURL+"/print-pc/v1/jobs/"+url.PathEscape(jobID)+"/state", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read server response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", apiError(resp.StatusCode, body)
	}
	var state protocol.JobState
	if err := json.Unmarshal(body, &state); err != nil {
		return "", errors.New("server response could not be read")
	}
	if !state.State.Valid() {
		return "", errors.New("server returned an unknown job state")
	}
	return state.State, nil
}

// Report sends the one report for a job. The caller retries a lost report with
// the same result; this method sends it once.
func (c *Client) Report(ctx context.Context, jobID string, report protocol.Report) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	var out protocol.ReportResult
	status, err := c.do(ctx, "/print-pc/v1/jobs/"+url.PathEscape(jobID)+"/report", report, &out)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("report returned status %d", status)
	}
	return nil
}

// Heartbeat tells the service this print PC is alive.
func (c *Client) Heartbeat(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	req := protocol.HeartbeatRequest{PrintPC: c.printPCID, Version: c.version}
	var hb protocol.Heartbeat
	status, err := c.do(ctx, "/print-pc/v1/heartbeat", req, &hb)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("heartbeat returned status %d", status)
	}
	if !hb.OK {
		return errors.New("heartbeat was not accepted")
	}
	return nil
}

func (c *Client) do(ctx context.Context, path string, payload any, out any) (int, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNoContent {
		return resp.StatusCode, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("read server response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, apiError(resp.StatusCode, body)
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return resp.StatusCode, errors.New("server response could not be read")
		}
	}
	return resp.StatusCode, nil
}

// apiStatusError carries the HTTP status and protocol error code so callers
// can tell a permanent refusal from a failure worth retrying.
type apiStatusError struct {
	status int
	code   string
}

func (e *apiStatusError) Error() string {
	if e.code != "" {
		return fmt.Sprintf("server returned status %d (%s)", e.status, e.code)
	}
	return fmt.Sprintf("server returned status %d", e.status)
}

func statusCode(err error) (int, bool) {
	var se *apiStatusError
	if errors.As(err, &se) {
		return se.status, true
	}
	return 0, false
}

// isPermanentAPIError reports whether retrying the same request cannot help.
// Timeouts, rate limits, server errors and transport errors are retryable.
func isPermanentAPIError(err error) bool {
	status, ok := statusCode(err)
	if !ok {
		return false
	}
	if status == http.StatusRequestTimeout || status == http.StatusTooManyRequests {
		return false
	}
	return status >= 400 && status < 500
}

// apiError turns an API error body into an error with only the status and the
// protocol error code. The bearer token is never part of the message.
func apiError(status int, body []byte) error {
	var apiErr protocol.Error
	if err := json.Unmarshal(body, &apiErr); err == nil && apiErr.Error.Code != "" {
		return &apiStatusError{status: status, code: apiErr.Error.Code}
	}
	return &apiStatusError{status: status}
}

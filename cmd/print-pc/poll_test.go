package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

const (
	pollTestToken  = "harbour-test-token-9f2a"
	pollTestPrintPC = "harbour-front-pc"
)

var (
	pretendOnce sync.Once
	pretendBin  string
	pretendErr  error
	pretendDir  string
)

func TestMain(m *testing.M) {
	code := m.Run()
	if pretendDir != "" {
		_ = os.RemoveAll(pretendDir)
	}
	os.Exit(code)
}

func buildPretendSystem(t *testing.T) string {
	t.Helper()
	pretendOnce.Do(func() {
		_, file, _, ok := runtime.Caller(0)
		if !ok {
			pretendErr = fmt.Errorf("cannot find the test source folder")
			return
		}
		repoRoot := filepath.Join(filepath.Dir(file), "..", "..")
		dir, err := os.MkdirTemp("", "print-pc-pretend-")
		if err != nil {
			pretendErr = fmt.Errorf("create temp folder: %w", err)
			return
		}
		pretendDir = dir
		name := "pretend-system"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		out := filepath.Join(dir, name)
		cmd := exec.Command("go", "build", "-o", out, "./cmd/pretend-system")
		cmd.Dir = repoRoot
		if data, err := cmd.CombinedOutput(); err != nil {
			pretendErr = fmt.Errorf("build pretend-system: %v: %s", err, data)
			return
		}
		pretendBin = out
	})
	if pretendErr != nil {
		t.Fatal(pretendErr)
	}
	return pretendBin
}

func writeTestCert(t *testing.T) (certPath, keyPath string, pool *x509.CertPool) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey() error = %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "pretend-system test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate() error = %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("MarshalECPrivateKey() error = %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	dir := t.TempDir()
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	pool = x509.NewCertPool()
	if !pool.AppendCertsFromPEM(certPEM) {
		t.Fatal("failed to add test certificate to pool")
	}
	return certPath, keyPath, pool
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	return addr
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type fakeService struct {
	cmd    *exec.Cmd
	addr   string
	token  string
	pool   *x509.CertPool
	out    *lockedBuffer
	mu     sync.Mutex
	closed bool
}

func startFakeService(t *testing.T, bin, addr, certPath, keyPath, token string, pool *x509.CertPool) *fakeService {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	var lastLog string
	for {
		fs := &fakeService{addr: addr, token: token, pool: pool, out: &lockedBuffer{}}
		cmd := exec.Command(bin,
			"-mode=print-service",
			"-addr="+addr,
			"-token="+token,
			"-cert="+certPath,
			"-key="+keyPath,
		)
		cmd.Stdout = fs.out
		cmd.Stderr = fs.out
		if err := cmd.Start(); err == nil {
			fs.cmd = cmd
			if fs.waitReady(1500 * time.Millisecond) {
				t.Cleanup(func() { fs.stop() })
				return fs
			}
			lastLog = fs.stop()
		} else {
			lastLog = err.Error()
		}
		if time.Now().After(deadline) {
			t.Fatalf("pretend-system did not start on %s: %s", addr, lastLog)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (f *fakeService) testClient() *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:    f.pool,
				MinVersion: tls.VersionTLS12,
			},
		},
	}
}

func (f *fakeService) waitReady(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	client := f.testClient()
	defer client.CloseIdleConnections()
	body, err := json.Marshal(protocol.HeartbeatRequest{PrintPC: pollTestPrintPC, Version: "test"})
	if err != nil {
		return false
	}
	for time.Now().Before(deadline) {
		req, err := http.NewRequest(http.MethodPost, "https://"+f.addr+"/print-pc/v1/heartbeat", bytes.NewReader(body))
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+f.token)
			req.Header.Set("Content-Type", "application/json")
			resp, err := client.Do(req)
			if err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return true
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false
}

func (f *fakeService) stop() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cmd != nil && !f.closed {
		f.closed = true
		_ = f.cmd.Process.Kill()
		_ = f.cmd.Wait()
	}
	return f.out.String()
}

func enqueueFake(t *testing.T, f *fakeService, pages int) protocol.Job {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"printer_id": "harbour-front",
		"pages":      pages,
		"copies":     1,
		"paper":      protocol.PaperA4,
	})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, "https://"+f.addr+"/pretend/v1/jobs", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("new enqueue request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	client := f.testClient()
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("enqueue request: %v", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read enqueue response: %v", err)
	}
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("enqueue status = %d, want 201 (body %s)", resp.StatusCode, data)
	}
	var job protocol.Job
	if err := json.Unmarshal(data, &job); err != nil {
		t.Fatalf("enqueue body is not JSON: %v", err)
	}
	return job
}

func testConfig(addr, token, certPath, workDir string) Config {
	return Config{
		ServiceURL:     "https://" + addr,
		PrintPCID:      pollTestPrintPC,
		Token:          token,
		Queue:          "Harbour Front",
		PrinterID:      "harbour-front",
		CAFile:         certPath,
		TempDir:        workDir,
		TimeoutMinutes: 5,
		PollSeconds:    1,
	}
}

func readFileString(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(data)
}

func waitForLog(t *testing.T, path, substr string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		text := readFileString(path)
		if strings.Contains(text, substr) {
			return text
		}
		if time.Now().After(deadline) {
			t.Fatalf("log %s did not contain %q within %v; log:\n%s", path, substr, timeout, text)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func waitJob(t *testing.T, jobs <-chan protocol.Job, timeout time.Duration) protocol.Job {
	t.Helper()
	select {
	case job := <-jobs:
		return job
	case <-time.After(timeout):
		t.Fatalf("no job claimed within %v", timeout)
		return protocol.Job{}
	}
}

func TestPollerClaimsJob(t *testing.T) {
	bin := buildPretendSystem(t)
	certPath, keyPath, pool := writeTestCert(t)
	addr := freeAddr(t)
	fake := startFakeService(t, bin, addr, certPath, keyPath, pollTestToken, pool)
	want := enqueueFake(t, fake, 2)

	workDir := t.TempDir()
	const distinctiveName = "harbour-confidential-7f3a.pdf"
	const distinctiveBody = "harbour private page body"
	if err := os.WriteFile(filepath.Join(workDir, distinctiveName), []byte(distinctiveBody), 0o600); err != nil {
		t.Fatalf("write private file: %v", err)
	}
	logPath := filepath.Join(workDir, "logs", "print-pc.log")

	cfg := testConfig(addr, pollTestToken, certPath, workDir)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config invalid: %v", err)
	}
	client, err := NewClient(cfg)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	defer client.Close()
	logger, err := NewLogger(logPath, logMaxBytes, logMaxFiles, cfg.Token)
	if err != nil {
		t.Fatalf("NewLogger() error = %v", err)
	}
	defer logger.Close()

	jobs := make(chan protocol.Job, 4)
	poller := &Poller{
		Client:      client,
		Logger:      logger,
		WaitSeconds: cfg.PollSeconds,
		BackoffBase: 50 * time.Millisecond,
		BackoffMax:  500 * time.Millisecond,
		OnJob:       func(job protocol.Job) { jobs <- job },
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- poller.Run(ctx) }()

	var got protocol.Job
	select {
	case got = <-jobs:
	case <-time.After(10 * time.Second):
		cancel()
		<-done
		t.Fatalf("poller did not claim a job; log:\n%s", readFileString(logPath))
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("poller.Run() error = %v, want nil on stop", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("poller did not stop after cancel")
	}
	logger.Close()

	if got.JobID != want.JobID || got.Pages != want.Pages {
		t.Errorf("claimed job = %+v, want job %q pages %d", got, want.JobID, want.Pages)
	}
	logText := readFileString(logPath)
	if !strings.Contains(logText, "job claimed") || !strings.Contains(logText, want.JobID) {
		t.Errorf("log does not record the claimed job id:\n%s", logText)
	}
	if strings.Contains(logText, pollTestToken) {
		t.Errorf("log contains the bearer token:\n%s", logText)
	}
	if strings.Contains(logText, distinctiveName) {
		t.Errorf("log contains a file name:\n%s", logText)
	}
	if strings.Contains(logText, distinctiveBody) {
		t.Errorf("log contains file contents:\n%s", logText)
	}
}

func TestPollerWrongTokenLogsNoToken(t *testing.T) {
	bin := buildPretendSystem(t)
	certPath, keyPath, pool := writeTestCert(t)
	addr := freeAddr(t)
	_ = startFakeService(t, bin, addr, certPath, keyPath, pollTestToken, pool)

	const wrongToken = "wrong-secret-token-4b7c"
	workDir := t.TempDir()
	logPath := filepath.Join(workDir, "logs", "print-pc.log")
	cfg := testConfig(addr, wrongToken, certPath, workDir)
	client, err := NewClient(cfg)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	defer client.Close()
	logger, err := NewLogger(logPath, logMaxBytes, logMaxFiles, cfg.Token)
	if err != nil {
		t.Fatalf("NewLogger() error = %v", err)
	}
	defer logger.Close()

	poller := &Poller{
		Client:      client,
		Logger:      logger,
		WaitSeconds: cfg.PollSeconds,
		BackoffBase: 25 * time.Millisecond,
		BackoffMax:  200 * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- poller.Run(ctx) }()

	waitForLog(t, logPath, "unauthorized", 5*time.Second)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("poller.Run() error = %v, want nil on stop", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("poller did not stop after cancel")
	}
	logger.Close()

	logText := readFileString(logPath)
	if !strings.Contains(logText, "401") && !strings.Contains(logText, "unauthorized") {
		t.Errorf("log does not show the rejected token:\n%s", logText)
	}
	if strings.Contains(logText, wrongToken) || strings.Contains(logText, pollTestToken) {
		t.Errorf("log contains a token:\n%s", logText)
	}
}

func TestPollerReconnectsAfterServiceRestart(t *testing.T) {
	bin := buildPretendSystem(t)
	certPath, keyPath, pool := writeTestCert(t)
	addr := freeAddr(t)
	fake := startFakeService(t, bin, addr, certPath, keyPath, pollTestToken, pool)
	first := enqueueFake(t, fake, 1)

	workDir := t.TempDir()
	logPath := filepath.Join(workDir, "logs", "print-pc.log")
	cfg := testConfig(addr, pollTestToken, certPath, workDir)
	client, err := NewClient(cfg)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	defer client.Close()
	logger, err := NewLogger(logPath, logMaxBytes, logMaxFiles, cfg.Token)
	if err != nil {
		t.Fatalf("NewLogger() error = %v", err)
	}
	defer logger.Close()

	jobs := make(chan protocol.Job, 8)
	poller := &Poller{
		Client:      client,
		Logger:      logger,
		WaitSeconds: cfg.PollSeconds,
		BackoffBase: 50 * time.Millisecond,
		BackoffMax:  300 * time.Millisecond,
		OnJob:       func(job protocol.Job) { jobs <- job },
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- poller.Run(ctx) }()

	got1 := waitJob(t, jobs, 10*time.Second)
	if got1.JobID != first.JobID {
		t.Fatalf("first claim = %q, want %q", got1.JobID, first.JobID)
	}

	fake.stop()
	waitForLog(t, logPath, "request failed", 5*time.Second)

	restarted := startFakeService(t, bin, addr, certPath, keyPath, pollTestToken, pool)
	want2 := enqueueFake(t, restarted, 3)

	got2 := waitJob(t, jobs, 10*time.Second)
	if got2.JobID != want2.JobID {
		t.Fatalf("claim after restart = %q, want %q", got2.JobID, want2.JobID)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("poller.Run() error = %v, want nil on stop", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("poller did not stop after cancel")
	}
	logger.Close()

	logText := readFileString(logPath)
	if !strings.Contains(logText, want2.JobID) {
		t.Errorf("log does not record the job after reconnect:\n%s", logText)
	}
	if strings.Contains(logText, pollTestToken) {
		t.Errorf("log contains the bearer token:\n%s", logText)
	}
}

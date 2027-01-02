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
	"path/filepath"
	"strings"
	"time"
)

type pairExchangeRequest struct {
	Code        string `json:"code"`
	Version     string `json:"version"`
	Queue       string `json:"queue"`
	PrinterName string `json:"printer_name"`
	Color       bool   `json:"color"`
}

type pairExchangeResponse struct {
	PrintPCID   string `json:"print_pc_id"`
	PrinterID   string `json:"printer_id"`
	PrinterName string `json:"printer_name"`
	Token       string `json:"token"`
}

// Injectable so tests on every platform can simulate a refused folder outside
// the install roots, watch the lock and rule checks before the pairing request,
// and simulate an existing config file that fails the rule.
var (
	checkConfigFolderRoot = checkConfigFolderRootPlatform
	lockConfigFolder      = lockConfigFolderPlatform
	checkConfigFolder     = checkConfigFolderRulePlatform
	checkConfigFile       = checkConfigFileRulePlatform
)

// pairTransport builds the HTTP transport for the pairing request. Tests
// replace it to trust a local test server without a config ca_file.
var pairTransport = func(tlsConfig *tls.Config) *http.Transport {
	return &http.Transport{TLSClientConfig: tlsConfig}
}

type pairServiceError struct {
	status int
	err    error
}

func (e *pairServiceError) Error() string {
	return e.err.Error()
}

func (e *pairServiceError) Unwrap() error {
	return e.err
}

type setupPairResult struct {
	config   Config
	response pairExchangeResponse
	codeSent bool
}

func pairPrintPC(ctx context.Context, service, code, configPath, queue, name string, color bool) error {
	cfg, u, err := preparePairConfig(configPath, service)
	if err != nil {
		return err
	}
	result, err := exchangePairCode(ctx, u, cfg, code, queue, name, color)
	if err != nil {
		return err
	}
	cfg = applyPairResult(cfg, service, queue, result, filepath.Dir(configPath))
	if err := writeConfigFile(configPath, cfg); err != nil {
		return err
	}
	fmt.Println("Print computer paired. Config saved.")
	return nil
}

// pairForSetup runs the same pairing step as -pair for the setup page. It
// returns the trusted config and the pairing response without writing the
// config file, so the page can write it with the setup system and show the
// pairing errors itself. codeSent is false when the pairing code was never
// sent to the service (a folder rule or trusted config failure).
func pairForSetup(ctx context.Context, configPath, service, code, queue, name string, color bool) (setupPairResult, error) {
	cfg, u, err := preparePairConfig(configPath, service)
	if err != nil {
		return setupPairResult{codeSent: false}, err
	}
	result, err := exchangePairCode(ctx, u, cfg, code, queue, name, color)
	if err != nil {
		return setupPairResult{codeSent: true}, err
	}
	return setupPairResult{config: cfg, response: result, codeSent: true}, nil
}

// preparePairConfig checks the config folder and its rule, locks it, checks
// the rule again, probes that it is writable and loads a trusted existing
// config, all before the pairing code is sent.
func preparePairConfig(configPath, service string) (Config, *url.URL, error) {
	configDir := filepath.Dir(configPath)
	if err := checkConfigFolderRoot(configDir); err != nil {
		return Config{}, nil, err
	}
	u, err := url.Parse(service)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return Config{}, nil, errors.New("service must be an https URL")
	}
	u.Path = strings.TrimRight(u.Path, "/")

	if err := checkConfigFolder(configDir); err != nil {
		return Config{}, nil, err
	}
	folderExisted := true
	if _, statErr := os.Lstat(configDir); os.IsNotExist(statErr) {
		folderExisted = false
	}
	if err := lockConfigFolder(configDir); err != nil {
		if !folderExisted {
			removeConfigFolderIfEmpty(configDir)
		}
		return Config{}, nil, err
	}
	// Re-check after locking so a swap between the first check and the lock is
	// caught before the pairing code is sent.
	if err := checkConfigFolder(configDir); err != nil {
		return Config{}, nil, err
	}
	if err := probeConfigFolder(configDir); err != nil {
		return Config{}, nil, err
	}

	cfg, err := loadTrustedConfig(configPath, configDir)
	if err != nil {
		return Config{}, nil, err
	}
	return cfg, u, nil
}

// exchangePairCode sends the pairing exchange request to the service.
func exchangePairCode(ctx context.Context, u *url.URL, cfg Config, code, queue, name string, color bool) (pairExchangeResponse, error) {
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.CAFile != "" {
		pem, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return pairExchangeResponse{}, errors.New("CA file could not be read")
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return pairExchangeResponse{}, errors.New("CA file has no valid certificates")
		}
		tlsConfig.RootCAs = pool
	}
	if name == "" {
		name = queue
	}
	if name == "" {
		name = "Printer"
	}
	transport := pairTransport(tlsConfig)
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport:     transport,
		Timeout:       20 * time.Second,
		CheckRedirect: checkSameHostHTTPS,
	}
	body, _ := json.Marshal(pairExchangeRequest{Code: code, Version: programVersion, Queue: queue, PrinterName: name, Color: color})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String()+"/print-pc/v1/pair", bytes.NewReader(body))
	if err != nil {
		return pairExchangeResponse{}, errors.New("pair request could not be made")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return pairExchangeResponse{}, errors.New("pair request failed")
	}
	defer resp.Body.Close()
	if err := pairExchangeError(resp); err != nil {
		return pairExchangeResponse{}, err
	}
	var result pairExchangeResponse
	if json.NewDecoder(resp.Body).Decode(&result) != nil || result.Token == "" || result.PrintPCID == "" || result.PrinterID == "" {
		return pairExchangeResponse{}, errors.New("pair response could not be read")
	}
	return result, nil
}

// pairExchangeError turns a refused pairing exchange into the plain message
// -pair shows. A 400 answer carries the service's own message; the pairing
// code was not used in that case and is still good.
func pairExchangeError(resp *http.Response) error {
	if resp.StatusCode == http.StatusBadRequest {
		var apiErr struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&apiErr)
		message := strings.TrimSpace(apiErr.Error.Message)
		if strings.Contains(strings.ToLower(message), "printer name") {
			return &pairServiceError{status: resp.StatusCode, err: errors.New("the printer name was refused; use only letters, digits, space and -_.()/& (at most 60 characters), and pass a simple name with -name. The pairing code was not used and is still good.")}
		}
		if message != "" {
			return &pairServiceError{status: resp.StatusCode, err: errors.New("pairing was refused: " + message + " The pairing code was not used and is still good.")}
		}
		return &pairServiceError{status: resp.StatusCode, err: errors.New("pairing was refused. The pairing code was not used and is still good.")}
	}
	if resp.StatusCode != http.StatusOK {
		return &pairServiceError{status: resp.StatusCode, err: errors.New("pairing code is not valid or could not be used")}
	}
	return nil
}

// applyPairResult fills the config fields from a successful pairing response.
func applyPairResult(cfg Config, service, queue string, result pairExchangeResponse, configDir string) Config {
	if queue != "" {
		cfg.Queue = queue
	}
	if cfg.Queue == "" {
		cfg.Queue = "Front office"
	}
	cfg.ServiceURL = strings.TrimRight(service, "/")
	cfg.PrintPCID = result.PrintPCID
	cfg.PrinterID = result.PrinterID
	cfg.Token = result.Token
	if cfg.TempDir == "" {
		cfg.TempDir = filepath.Join(configDir, "tmp")
	}
	if cfg.TimeoutMinutes == 0 {
		cfg.TimeoutMinutes = 30
	}
	if cfg.PollSeconds == 0 {
		cfg.PollSeconds = 25
	}
	return cfg
}

// writeConfigFile writes the config atomically with mode 0600 in its folder.
func writeConfigFile(configPath string, cfg Config) error {
	configDir := filepath.Dir(configPath)
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return errors.New("config could not be written")
	}
	tmp, err := os.CreateTemp(configDir, ".print-pc-config-*")
	if err != nil {
		return errors.New("config could not be written")
	}
	defer os.Remove(tmp.Name())
	if err = tmp.Chmod(0600); err == nil {
		_, err = tmp.Write(data)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), configPath)
	}
	if err != nil {
		return errors.New("config could not be written")
	}
	return nil
}

// loadTrustedConfig reads an existing config only when the file itself passes
// the protected-file rule. A config file that fails the rule is ignored and
// treated as no config, so a planted config cannot point ca_file at a foreign
// CA. A config that is a directory cannot be replaced and is refused before
// the pairing code is sent.
func loadTrustedConfig(configPath, configDir string) (Config, error) {
	info, err := os.Lstat(configPath)
	if os.IsNotExist(err) {
		return Config{}, nil
	}
	if err != nil {
		return Config{}, errors.New("config could not be read")
	}
	if info.Mode()&os.ModeSymlink != 0 {
		printOldConfigIgnored(configPath)
		return Config{}, nil
	}
	if err := checkConfigFile(configPath, configDir); err != nil {
		if info.IsDir() {
			return Config{}, errors.New("config could not be read")
		}
		printOldConfigIgnored(configPath)
		return Config{}, nil
	}
	if info.IsDir() {
		return Config{}, errors.New("config could not be read")
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		return Config{}, errors.New("config could not be read")
	}
	var cfg Config
	if json.Unmarshal(data, &cfg) != nil {
		return Config{}, errors.New("config is not valid")
	}
	return cfg, nil
}

// printOldConfigIgnored prints one line when an existing config is ignored, so
// the person knows pairing did not keep it. It prints only the config path.
func printOldConfigIgnored(configPath string) {
	fmt.Println("Old config ignored (not written by Open Print Room): " + configPath)
}

// removeConfigFolderIfEmpty removes a config folder that pairing created when
// the lock failed and the folder is empty. It removes only the config folder
// itself, never its parents, so a failed non-elevated attempt does not leave a
// folder owned by that person that blocks a later try as administrator.
func removeConfigFolderIfEmpty(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		return
	}
	_ = os.Remove(dir)
}

// probeConfigFolder makes sure the locked config folder can be written before
// the pairing code is sent. A code works only once, so a config that cannot be
// saved must be refused first.
func probeConfigFolder(dir string) error {
	probe, err := os.CreateTemp(dir, ".print-pc-config-*")
	if err != nil {
		return errors.New("config folder is not writable")
	}
	probeName := probe.Name()
	closeErr := probe.Close()
	removeErr := os.Remove(probeName)
	if closeErr != nil || removeErr != nil {
		return errors.New("config folder is not writable")
	}
	return nil
}

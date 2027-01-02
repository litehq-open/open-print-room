package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const pairRestartFallback = " Restart the print-pc service by hand to use the new pairing."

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

// refreshServiceAfterPair is provided by the platform code. It restarts the
// print-pc service when it is installed and returns a plain sentence for the
// person about what happened.
var refreshServiceAfterPair = refreshServiceAfterPairPlatform

func parsePairService(service string) (*url.URL, error) {
	u, err := url.Parse(service)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("service must be an https URL")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u, nil
}

func exchangePair(ctx context.Context, service, code, queue, name string, color bool, caFile string) (pairExchangeResponse, error) {
	u, err := parsePairService(service)
	if err != nil {
		return pairExchangeResponse{}, err
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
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
	transport := &http.Transport{TLSClientConfig: tlsConfig}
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
	if resp.StatusCode != http.StatusOK {
		return pairExchangeResponse{}, errors.New("pairing code is not valid or could not be used")
	}
	var result pairExchangeResponse
	if json.NewDecoder(resp.Body).Decode(&result) != nil || result.Token == "" || result.PrintPCID == "" || result.PrinterID == "" {
		return pairExchangeResponse{}, errors.New("pair response could not be read")
	}
	return result, nil
}

func pairPrintPC(ctx context.Context, service, code, configPath, queue, name string, color bool) error {
	if _, err := parsePairService(service); err != nil {
		return err
	}
	if err := checkConfigFolder(configPath); err != nil {
		return err
	}

	var cfg Config
	data, err := os.ReadFile(configPath)
	if err == nil {
		if json.Unmarshal(data, &cfg) != nil {
			return errors.New("config is not valid")
		}
	} else if !os.IsNotExist(err) {
		return errors.New("config could not be read")
	}

	// A second pairing without -queue keeps the queue already in the config
	// instead of telling the service an empty queue and the name "Printer".
	if queue == "" {
		queue = cfg.Queue
	}
	result, err := exchangePair(ctx, service, code, queue, name, color, cfg.CAFile)
	if err != nil {
		return err
	}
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
		cfg.TempDir = filepath.Join(filepath.Dir(configPath), "tmp")
	}
	if cfg.TimeoutMinutes == 0 {
		cfg.TimeoutMinutes = 30
	}
	if cfg.PollSeconds == 0 {
		cfg.PollSeconds = 25
	}
	if err := writeConfigFile(configPath, cfg); err != nil {
		return err
	}
	message, refreshErr := refreshServiceAfterPair(ctx)
	if refreshErr != nil && message == "" {
		message = pairRestartFallback
	}
	if message == "" {
		message = pairRestartFallback
	}
	fmt.Println("Print computer paired. Config saved." + message)
	return nil
}

func writeConfigFile(configPath string, cfg Config) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return errors.New("config could not be written")
	}
	if err := os.MkdirAll(filepath.Dir(configPath), 0700); err != nil {
		return errors.New("config could not be written")
	}
	tmp, err := os.CreateTemp(filepath.Dir(configPath), ".print-pc-config-*")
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

// checkConfigFolder makes sure the config folder can be written before the
// pairing code is sent. A code works only once, so a config that cannot be
// saved must be refused first.
func checkConfigFolder(configPath string) error {
	dir := filepath.Dir(configPath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return errors.New("config folder could not be created")
	}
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

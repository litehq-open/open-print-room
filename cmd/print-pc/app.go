package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	logMaxBytes = 1 << 20
	logMaxFiles = 3
)

// runApp loads the config, opens the log and runs the poll loop until ctx is
// cancelled.
func runApp(ctx context.Context, configPath string) error {
	var err error
	configPath, err = filepath.Abs(configPath)
	if err != nil {
		return fmt.Errorf("cannot resolve config path: %w", err)
	}
	if err := CheckTokenFileACL(configPath); err != nil {
		return err
	}
	cfg, err := LoadConfig(configPath)
	if err != nil {
		return err
	}
	cfg, err = resolveConfigPaths(configPath, cfg)
	if err != nil {
		return err
	}
	journalPath := strings.TrimSpace(cfg.JournalPath)
	if journalPath == "" {
		journalPath = filepath.Join(filepath.Dir(configPath), "journal.json")
	}
	logDir := filepath.Join(filepath.Dir(configPath), "logs")
	dirs := []string{filepath.Dir(os.Args[0]), filepath.Dir(configPath), cfg.TempDir, filepath.Dir(journalPath), logDir}
	logPath := filepath.Join(logDir, "print-pc.log")
	// Inspect every existing protected path before creating anything. A bad
	// existing ACL must stop startup without partially preparing other paths.
	var missingDirs []string
	for _, dir := range dirs {
		info, statErr := os.Stat(dir)
		if statErr == nil {
			if !info.IsDir() {
				return fmt.Errorf("protected path is not a directory")
			}
			if err := CheckTokenFileACL(dir); err != nil {
				return err
			}
		} else if os.IsNotExist(statErr) {
			missingDirs = append(missingDirs, dir)
		} else {
			return fmt.Errorf("cannot inspect protected directory")
		}
	}
	for _, path := range []string{logPath, journalPath} {
		if _, statErr := os.Stat(path); statErr == nil {
			if err := CheckTokenFileACL(path); err != nil {
				return err
			}
		} else if !os.IsNotExist(statErr) {
			return fmt.Errorf("cannot inspect protected file permissions")
		}
	}
	for _, dir := range missingDirs {
		if err := secureProtectedDirectory(dir); err != nil {
			return err
		}
	}
	logger, err := NewLogger(logPath, logMaxBytes, logMaxFiles, cfg.Token)
	if err != nil {
		return err
	}
	defer logger.Close()

	client, err := NewClient(cfg)
	if err != nil {
		logger.Error("configuration error: " + err.Error())
		return err
	}
	defer client.Close()

	logger.Info(fmt.Sprintf("starting print-pc %s print_pc=%s printer=%s", programVersion, cfg.PrintPCID, cfg.PrinterID))

	events := winEventLog{}

	journal := NewJournal(journalPath)

	printer := &JobPrinter{
		Client:  client,
		Logger:  logger,
		Queue:   cfg.Queue,
		TempDir: cfg.TempDir,
		Driver:  winDriverVersion{},
		Spooler: winSpooler{},
		Events:  events,
		Journal: journal,
		Timeout: time.Duration(cfg.TimeoutMinutes) * time.Minute,
	}
	printer.Recover(ctx)

	p := &Poller{
		Client:      client,
		Logger:      logger,
		WaitSeconds: cfg.PollSeconds,
		BackoffBase: time.Second,
		BackoffMax:  60 * time.Second,
		Handle:      printer.ProcessJob,
	}
	err = p.Run(ctx)
	logger.Info("print-pc stopped")
	return err
}

// enablePrintLog is retained for focused event log tests. Service startup
// does not call it; the install command owns event log state.
func enablePrintLog(ctx context.Context, events eventLog, logger *Logger) {
	if events == nil {
		return
	}
	switchedOn, err := events.Enable(ctx)
	if err != nil {
		if logger != nil {
			logger.Warn("print service event log could not be switched on: " + err.Error())
		}
		return
	}
	if switchedOn && logger != nil {
		logger.Info("print service operational log was off; switched it on")
	}
}

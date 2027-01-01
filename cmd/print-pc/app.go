package main

import (
	"context"
	"fmt"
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
	if err := CheckTokenFileACL(configPath); err != nil {
		return err
	}
	cfg, err := LoadConfig(configPath)
	if err != nil {
		return err
	}

	logPath := filepath.Join(filepath.Dir(configPath), "logs", "print-pc.log")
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
	enablePrintLog(ctx, events, logger)

	journalPath := strings.TrimSpace(cfg.JournalPath)
	if journalPath == "" {
		journalPath = filepath.Join(filepath.Dir(configPath), "journal.json")
	}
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

// enablePrintLog switches on the print service event log at service start.
// A failure is logged and does not stop printing; event_pages then stays null.
// When the log was actually switched on, one plain line records that fact.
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

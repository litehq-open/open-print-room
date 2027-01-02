package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
)

// programVersion is sent in the heartbeat request.
const programVersion = "1.0.0"

func main() {
	configPath := flag.String("config", defaultConfigPath(), "path to the print-pc config file")
	pairMode := flag.Bool("pair", false, "pair this print computer")
	serviceURL := flag.String("service", "", "service https URL")
	pairCode := flag.String("code", "", "one-time pairing code")
	queue := flag.String("queue", "", "printer queue")
	name := flag.String("name", "", "printer display name")
	color := flag.Bool("color", false, "printer supports color")
	install := flag.Bool("install", false, "install and start the Windows service")
	uninstall := flag.Bool("uninstall", false, "stop and remove the Windows service")
	flag.Parse()
	modes := 0
	for _, enabled := range []bool{*install, *uninstall, *pairMode} {
		if enabled {
			modes++
		}
	}
	if modes > 1 {
		fmt.Fprintln(os.Stderr, "print-pc: choose only one of -install, -uninstall or -pair")
		os.Exit(1)
	}
	if *install || *uninstall {
		var err error
		if *install {
			err = installMode(*configPath)
		} else {
			err = uninstallMode()
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "print-pc:", err)
			os.Exit(1)
		}
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	var err error
	if *pairMode {
		if *serviceURL == "" || *pairCode == "" {
			err = fmt.Errorf("-pair requires -service and -code")
		} else {
			err = pairPrintPC(ctx, *serviceURL, *pairCode, *configPath, *queue, *name, *color)
		}
	} else {
		err = runPlatform(ctx, *configPath)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "print-pc:", err)
		os.Exit(1)
	}
}

// installMode installs the service and prints the one-line success message.
func installMode(configPath string) error {
	if err := installPlatform(configPath); err != nil {
		return err
	}
	fmt.Println("Installed and running.")
	return nil
}

// uninstallMode removes the service and prints the one-line success message.
func uninstallMode() error {
	if err := uninstallPlatform(); err != nil {
		return err
	}
	fmt.Println("Removed. Settings and logs stay in the data folder.")
	return nil
}

// defaultConfigPath returns %ProgramData%\Open Print Room\print-pc.json on
// Windows. The environment variable is honoured on every system so that the
// path logic can be tested anywhere.
func defaultConfigPath() string {
	if dir := os.Getenv("ProgramData"); dir != "" {
		return filepath.Join(dir, "Open Print Room", "print-pc.json")
	}
	if runtime.GOOS == "windows" {
		return `C:\ProgramData\Open Print Room\print-pc.json`
	}
	return filepath.Join(os.TempDir(), "OpenPrintRoom", "print-pc.json")
}

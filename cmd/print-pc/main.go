package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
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
	uninstallAll := flag.Bool("uninstall-all", false, "confirm and remove the service, program, settings and logs")
	finishUninstall := flag.String("finish-uninstall", "", "internal: finish removing the program files after the parent exits (parent process id)")
	flag.Parse()
	finishUninstallMode := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "finish-uninstall" {
			finishUninstallMode = true
		}
	})
	modes := 0
	for _, enabled := range []bool{*install, *uninstall, *uninstallAll, *pairMode, finishUninstallMode} {
		if enabled {
			modes++
		}
	}
	if modes > 1 {
		fmt.Fprintln(os.Stderr, "print-pc: choose only one of -install, -uninstall, -uninstall-all, -pair or -finish-uninstall")
		os.Exit(1)
	}
	if finishUninstallMode {
		if err := finishUninstallPlatform(*finishUninstall); err != nil {
			fmt.Fprintln(os.Stderr, "print-pc:", err)
			os.Exit(1)
		}
		return
	}
	if *uninstallAll {
		removed, err := uninstallAllPlatform()
		if err != nil {
			fmt.Fprintln(os.Stderr, "print-pc:", err)
			os.Exit(1)
		}
		if removed {
			fmt.Println("Finishing removal.")
		}
		return
	}
	if *install || *uninstall {
		var err error
		if *install {
			err = installPlatform(*configPath)
		} else {
			err = uninstallPlatform()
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

// parseFinishUninstallPID accepts only a positive numeric parent process id.
func parseFinishUninstallPID(value string) (int, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, fmt.Errorf("finish-uninstall requires a parent process id")
	}
	pid, err := strconv.Atoi(value)
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("finish-uninstall requires a positive parent process id")
	}
	return pid, nil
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

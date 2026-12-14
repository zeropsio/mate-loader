// Command mate-boot is the bootstrap under the release loader: installed and
// replaced only by mate-boot install --from (zcp's birth or crossing), never by the loader. It
// keeps the units, picks which loader runs (good, or prev after three failed runs in a row or 24 h
// without a discovery), proves a staged newer loader on throwaway state before promoting it, and
// takes no network action.
//
//	mate-boot run [args]       one loader run (mate-loader.service)
//	mate-boot wake             mate-loader wake, or a direct start when the loader cannot (mate-loader-wake.service)
//	mate-boot units            write the units when they differ, reload and enable
//	mate-boot install --from <dir>   verify and install the bootstrap and loader, units, wake (zcp cross-loader, C12)
//	mate-boot status           print loader/boot.json
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/zeropsio/mate-loader/internal/units"
)

func systemctl(args ...string) error {
	out, err := exec.Command("systemctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl %v: %w: %s", args, err, out)
	}
	return nil
}

func main() {
	b := &Boot{
		Store:     units.StoreDir,
		UnitsDir:  units.SystemdDir,
		Link:      units.LoaderLink,
		BootBin:   units.BootPath,
		Now:       time.Now,
		Systemctl: systemctl,
		Stdout:    os.Stdout,
		Stderr:    os.Stderr,
	}
	if v := os.Getenv("MATE_BOOT_STORE"); v != "" { // tests and a dry run only
		b.Store, b.UnitsDir, b.Link, b.BootBin = v, "", "", ""
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	cmd, args := "run", os.Args[1:]
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "run":
		os.Exit(b.Run(ctx, args))
	case "wake":
		os.Exit(b.Wake(ctx))
	case "units":
		if err := b.EnsureUnits(); err != nil {
			fmt.Fprintln(os.Stderr, "mate-boot units:", err)
			os.Exit(1)
		}
	case "install":
		fs := flag.NewFlagSet("install", flag.ExitOnError)
		from := fs.String("from", "", "directory with mate-boot, mate-loader and the loader release's release.json")
		fs.Parse(args)
		if err := b.Install(*from); err != nil {
			fmt.Fprintln(os.Stderr, "mate-boot install:", err)
			os.Exit(1)
		}
	case "status":
		raw, err := os.ReadFile(b.statePath())
		if err != nil {
			fmt.Fprintln(os.Stderr, "mate-boot status:", err)
			os.Exit(1)
		}
		os.Stdout.Write(raw)
	default:
		fmt.Fprintln(os.Stderr, "usage: mate-boot run|wake|units|install|status")
		os.Exit(2)
	}
}

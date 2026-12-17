// Command runner-bcvk runs GitHub Actions jobs in throwaway bcvk VMs; see
// README.md.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/cgwalters-forge/runner-bcvk/internal/network"
)

func run(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("runner-bcvk", flag.ContinueOnError)
	configPath := fs.String("config", "", "path to the JSON configuration file (required)")
	verbose := fs.Bool("verbose", false, "also log each poll")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *configPath == "" || fs.NArg() != 0 {
		return errors.New("usage: runner-bcvk [--verbose] --config FILE")
	}
	data, err := os.ReadFile(*configPath)
	if err != nil {
		return fmt.Errorf("reading configuration: %w", err)
	}
	c, err := parseConfig(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("%s: %w", *configPath, err)
	}
	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))
	svc, err := newGitHub(c)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	return newLauncher(c, svc, network.Unimplemented{}, log).Run(ctx)
}

func main() {
	if err := run(os.Args[1:], os.Stderr); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "runner-bcvk:", err)
		}
		os.Exit(2)
	}
}

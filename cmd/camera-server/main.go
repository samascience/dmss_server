// Command camera-server runs the four-camera viewer and the authenticated
// recorder bridge inside one container.
//
// It hands each program its private JSON file as standard input (never as an
// argument or environment variable), starts the bridge once the viewer
// answers, restarts transient failures with a back-off and stops both programs
// on errors that retrying would make worse, such as rejected credentials.
//
// "camera-server healthcheck" is the container health probe.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

func run(args []string, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "healthcheck" {
		return healthcheckCommand(args[1:], stderr)
	}
	return serveCommand(args, stderr)
}

func serveCommand(args []string, stderr io.Writer) int {
	var opts options
	flags := flag.NewFlagSet("camera-server", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&opts.listen, "listen", "0.0.0.0:8080", "viewer address inside the container; the published port decides who can reach it")
	flags.StringVar(&opts.viewerBin, "viewer", "/usr/local/bin/camera-web", "viewer program")
	flags.StringVar(&opts.bridgeBin, "bridge", "/usr/local/bin/dmss-bridge", "bridge program")
	flags.StringVar(&opts.viewerConfig, "viewer-config", "/run/secrets/viewer_config", "file with the viewer's private JSON, given to it on standard input")
	flags.StringVar(&opts.bridgeConfig, "bridge-config", "/run/secrets/bridge_config", "file with the bridge's private JSON, given to it on standard input")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(stderr, "unexpected arguments; private configuration is read from files, never from arguments")
		return 2
	}
	addr, err := probeAddr(opts.listen)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}

	logger := log.New(stderr, "supervisor: ", log.Ltime|log.Lmsgprefix)
	logger.Printf("The viewer has no login and listens on %s inside this container; the published port decides who can reach it.", opts.listen)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	s := &supervisor{opts: opts, timing: defaultTiming(), logf: logger.Printf, ready: viewerReady("http://" + addr + "/api/status")}
	s.run(ctx)
	return 0
}

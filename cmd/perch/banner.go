package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/dariopb/perch/pkg/observability"
	"golang.org/x/term"
)

const (
	birdOrange = "\x1b[38;2;244;81;30m"
	perchBlue  = "\x1b[38;2;65;105;225m"
	defaultFG  = "\x1b[39m"
)

func logReady(ctx context.Context, w io.Writer, cfg config, listen string) {
	agents := strings.Join(cfg.agents, ", ")
	if agents == "" {
		agents = cfg.defaultProvider()
	}
	if cfg.structuredStartup {
		observability.NewLogger(w, cfg.logLevel, "json").InfoContext(ctx, "Ready to perch.",
			"name", "Perch", "version", version, "protocol", "Agent Host Protocol",
			"http", listen, "ahp", ahpPath, "agents", agents)
		return
	}
	file, ok := w.(*os.File)
	color := ok && term.IsTerminal(int(file.Fd())) && os.Getenv("TERM") != "dumb" && os.Getenv("NO_COLOR") == ""
	writeBanner(w, version, listen, agents, color)
}

func writeBanner(w io.Writer, version, listen, agents string, color bool) {
	title := "Perch v" + version
	if !color {
		fmt.Fprintf(w, "%s | Agent Host Protocol | HTTP %s | AHP %s | Agents %s | Ready to perch.\n",
			title, listen, ahpPath, agents)
		return
	}
	fmt.Fprintf(w, `
%s          ▄████▄%s
%s        ▄███  ███▄%s
%s       ███████████▀%s     %s
%s      ███ ▀██████%s       Agent Host Protocol
%s     █████▄ ▀███%s
%s    ████▀ ▄████%s         HTTP   %s
%s   █████████▀%s           AHP    %s
%s       ▀▄ ▀▄%s            Agents %s
%s     ▀▀▀▀▀▀▀▀▀%s

  Ready to perch.
`, birdOrange, defaultFG,
		birdOrange, defaultFG,
		birdOrange, defaultFG, title,
		birdOrange, defaultFG,
		birdOrange, defaultFG,
		birdOrange, defaultFG, listen,
		birdOrange, defaultFG, ahpPath,
		birdOrange, defaultFG, agents,
		perchBlue, defaultFG)
}

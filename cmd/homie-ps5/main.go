// Command homie-ps5 is the Homie PlayStation 5 plugin.
//
//	homie-ps5 [serve]   speak MCP over stdio to the hub (the default)
//	homie-ps5 <command> the owner's live-test tool: runs one tool against a data dir, without a hub
//	homie-ps5 version   print the version
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/devXpro/homie/pluginkit"

	"github.com/devXpro/homie-ps5/internal/store"
	"github.com/devXpro/homie-ps5/internal/tools"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "0.0.0-dev"

const usage = `usage: homie-ps5 [serve | <command> [flags] [arguments] | version]

  serve                     speak MCP over stdio; the Homie hub runs this (default)

Commands, for trying a console without the hub:
  discover                  search the LAN for consoles
  psn-link                  link a PSN account and print its account ID; reads the npsso from stdin
  register                  register a console; reads the PIN from stdin
  status | wake | standby | home | apps
  press <button>...         e.g. press down down cross; --screenshot saves a picture after them
  search <text>             open the search, type with the D-pad, save a screenshot (--tab games|apps)
  youtube <query>           step 1 of a YouTube video: the query up to "Место поиска: YouTube"
  netflix <title>           open a title in Netflix, blind, up to its Play (--profile n --profiles n)
  screenshot                save a JPEG of the screen (-o shot.jpg)
  version                   print the version

Flags:
  --data-dir <dir>          where ps5.json lives (default $HOMIE_DATA_DIR, or ./data)
  --ps5 <id|name>           which console; not needed when only one is registered
  --host <ip>               the console's address (register)
  --account-id <base64>     the PSN account ID (register)
  --name <name>             the console's name (register)
  --repeat <n>              run the buttons n times (press)
  --tab games|apps          the search tab (search)
  --profile <n>, --profiles <n>  the Netflix profile from the top, and how many there are (netflix)
  --screenshot              take a screenshot after the presses (press)
  -o <file>                 where to save a screenshot (default screenshot.jpg)
  -v                        debug log on stderr
`

// app is what the commands run against; tests replace the streams and the environment.
type app struct {
	in       io.Reader
	out, err io.Writer
	newEnv   func(*store.Store) tools.Env
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	a := app{in: os.Stdin, out: os.Stdout, err: os.Stderr, newEnv: newEnv}
	err := a.run(ctx, os.Args[1:])
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "homie-ps5:", err)
		os.Exit(1)
	}
}

func (a app) run(ctx context.Context, args []string) error {
	cmd := "serve"
	if len(args) > 0 && len(args[0]) > 0 && args[0][0] != '-' {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "version":
		_, err := fmt.Fprintln(a.out, version)
		return err
	case "help", "-h", "--help":
		_, err := fmt.Fprint(a.out, usage)
		return err
	}
	opts, rest, err := parseFlags(cmd, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err := fmt.Fprint(a.out, usage)
		return err
	}
	if err != nil {
		return fmt.Errorf("%w\n%s", err, usage)
	}
	dir := opts.dataDir
	if dir == "" {
		if dir, err = pluginkit.DataDir(); err != nil {
			return err
		}
	}
	st := store.New(dir)
	env := a.newEnv(st)
	if c, ok := env.Console.(io.Closer); ok {
		defer c.Close()
	}
	if cmd == "serve" {
		if len(rest) > 0 {
			return fmt.Errorf("unexpected arguments %q\n%s", rest, usage)
		}
		setupLogging(a.err, opts.verbose, pluginkit.EnvLogLevel)
		return pluginkit.Serve(ctx, tools.New(env, version))
	}
	setupLogging(a.err, opts.verbose, "")
	// The MCP server's own log (connect, disconnect) is noise in a command's output; -v is for the protocol steps,
	// which the plugin logs through slog.
	if err := os.Setenv(pluginkit.EnvLogLevel, "warn"); err != nil {
		return err
	}
	return a.runCommand(ctx, env, cmd, opts, rest)
}

// setupLogging sends slog to stderr: stdout of serve is the MCP protocol. serve takes its level from the hub's
// environment variable; the CLI logs at INFO, or DEBUG with -v.
func setupLogging(w io.Writer, verbose bool, levelEnv string) {
	var level slog.Level
	switch {
	case verbose:
		level = slog.LevelDebug
	case levelEnv != "":
		if err := level.UnmarshalText([]byte(os.Getenv(levelEnv))); err != nil {
			level = slog.LevelInfo
		}
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level})))
}

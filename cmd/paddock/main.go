package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"gitlab.com/jmbyun/paddock/internal/api"
	"gitlab.com/jmbyun/paddock/internal/engine"
)

var version = "0.1.0-dev"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "paddock:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		usage(os.Stderr)
		return flag.ErrHelp
	}
	if args[0] == "version" || args[0] == "--version" {
		fmt.Printf("paddock version %s\n", version)
		return nil
	}

	switch args[0] {
	case "daemon":
		return daemonCommand(args[1:])
	case "run":
		return createCommand("run", args[1:])
	case "load", "resume":
		return createCommand(args[0], args[1:])
	case "ps":
		return psCommand(args[1:])
	case "exec":
		return execCommand(args[1:])
	case "logs":
		return logsCommand(args[1:])
	case "stop":
		return stopCommand(args[1:])
	default:
		usage(os.Stderr)
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func daemonCommand(args []string) error {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	host := fs.String("host", "", "daemon endpoint")
	state := fs.String("state", "", "state file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	endpoint := api.ResolveHost(*host)
	listener, err := api.Listen(endpoint)
	if err != nil {
		return err
	}
	defer listener.Close()
	statePath := *state
	if statePath == "" {
		statePath = api.DefaultStatePath()
	}
	mgr, err := engine.NewManager(statePath)
	if err != nil {
		return err
	}
	defer mgr.Close()

	fmt.Fprintf(os.Stderr, "paddock daemon listening on %s\n", endpoint)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	return api.Serve(ctx, listener, mgr)
}

func createCommand(mode string, args []string) error {
	fs := flag.NewFlagSet(mode, flag.ContinueOnError)
	name := fs.String("name", "", "unique instance name")
	cwd := fs.String("cwd", "", "absolute working directory")
	session := fs.String("session", "", "provider session ID")
	host := fs.String("host", "", "daemon endpoint")
	mcp := fs.String("mcp", "", "ACP MCP servers as a JSON array, or @FILE")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: paddock %s --name NAME --cwd PATH%s [--mcp JSON] IMAGE", mode, sessionUsage(mode))
	}
	if *name == "" {
		return errors.New("--name is required")
	}
	if *cwd == "" {
		var err error
		*cwd, err = os.Getwd()
		if err != nil {
			return err
		}
	}
	abs, err := filepath.Abs(*cwd)
	if err != nil {
		return err
	}
	if mode != "run" && *session == "" {
		return errors.New("--session is required")
	}

	client := api.NewClient(api.ResolveHost(*host))
	servers, err := readMCPServers(*mcp)
	if err != nil {
		return err
	}
	req := engine.CreateRequest{Name: *name, Image: fs.Arg(0), CWD: abs, SessionID: *session, MCPServers: servers}
	if mode == "load" {
		return client.CreateStream(context.Background(), mode, req, os.Stdout)
	}
	instance, err := client.Create(context.Background(), mode, req)
	if err != nil {
		return err
	}
	return printJSON(instance)
}

// readMCPServers accepts the servers inline or as @FILE, because a stdio server
// definition with its argv and environment is past the length where pasting it
// into a shell stays readable.
func readMCPServers(value string) ([]json.RawMessage, error) {
	if value == "" {
		return nil, nil
	}
	data := []byte(value)
	if strings.HasPrefix(value, "@") {
		contents, err := os.ReadFile(strings.TrimPrefix(value, "@"))
		if err != nil {
			return nil, err
		}
		data = contents
	}
	var servers []json.RawMessage
	if err := json.Unmarshal(data, &servers); err != nil {
		return nil, fmt.Errorf("--mcp must be a JSON array of server objects: %w", err)
	}
	return servers, nil
}

func psCommand(args []string) error {
	fs := flag.NewFlagSet("ps", flag.ContinueOnError)
	host := fs.String("host", "", "daemon endpoint")
	jsonOutput := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	instances, err := api.NewClient(api.ResolveHost(*host)).List(context.Background())
	if err != nil {
		return err
	}
	if *jsonOutput {
		return printJSON(instances)
	}
	fmt.Println("NAME\tIMAGE\tSESSION ID\tSTATUS\tCWD")
	for _, instance := range instances {
		fmt.Printf("%s\t%s\t%s\t%s\t%s\n", instance.Name, instance.Image, instance.SessionID, instance.State, instance.CWD)
	}
	return nil
}

func execCommand(args []string) error {
	fs := flag.NewFlagSet("exec", flag.ContinueOnError)
	host := fs.String("host", "", "daemon endpoint")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		return errors.New("usage: paddock exec NAME JSON")
	}
	var frame map[string]json.RawMessage
	if err := json.Unmarshal([]byte(fs.Arg(1)), &frame); err != nil {
		return fmt.Errorf("invalid JSON object: %w", err)
	}
	return api.NewClient(api.ResolveHost(*host)).Exec(context.Background(), fs.Arg(0), frame, os.Stdout)
}

func logsCommand(args []string) error {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	host := fs.String("host", "", "daemon endpoint")
	tail := fs.Int("tail", -1, "number of events from the end")
	follow := fs.Bool("follow", false, "follow live events")
	fs.BoolVar(follow, "f", false, "follow live events")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: paddock logs [--tail N] [--follow] NAME")
	}
	return api.NewClient(api.ResolveHost(*host)).Logs(context.Background(), fs.Arg(0), *tail, *follow, os.Stdout)
}

func stopCommand(args []string) error {
	fs := flag.NewFlagSet("stop", flag.ContinueOnError)
	host := fs.String("host", "", "daemon endpoint")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: paddock stop NAME")
	}
	return api.NewClient(api.ResolveHost(*host)).Stop(context.Background(), fs.Arg(0))
}

func sessionUsage(mode string) string {
	if mode == "run" {
		return ""
	}
	return " --session ID"
}

func printJSON(value any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(value)
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "usage: paddock COMMAND [OPTIONS]")
	fmt.Fprintln(w, "commands: daemon, run, ps, exec, logs, stop, resume, load, version")
	fmt.Fprintln(w, "endpoint: --host, then PADDOCK_HOST, then the platform default")
	fmt.Fprintln(w, strings.TrimSpace(""))
}

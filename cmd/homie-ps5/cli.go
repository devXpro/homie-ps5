package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/devXpro/homie-ps5/internal/tools"
)

// options are the flags of every command; a command uses the ones it needs.
type options struct {
	dataDir   string
	ps5       string
	host      string
	accountID string
	name      string
	repeat    int
	shot      bool
	tab       string
	profile   int
	profiles  int
	output    string
	verbose   bool
}

// parseFlags reads the flags of a command, wherever they stand among its arguments (search "Astro Bot" --tab apps), and
// returns the arguments that are not flags.
func parseFlags(cmd string, args []string) (options, []string, error) {
	var o options
	fs := flag.NewFlagSet("homie-ps5 "+cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.dataDir, "data-dir", "", "")
	fs.StringVar(&o.ps5, "ps5", "", "")
	fs.StringVar(&o.host, "host", "", "")
	fs.StringVar(&o.accountID, "account-id", "", "")
	fs.StringVar(&o.name, "name", "", "")
	fs.IntVar(&o.repeat, "repeat", 0, "")
	fs.BoolVar(&o.shot, "screenshot", false, "")
	fs.StringVar(&o.tab, "tab", "", "")
	fs.IntVar(&o.profile, "profile", 0, "")
	fs.IntVar(&o.profiles, "profiles", 0, "")
	fs.StringVar(&o.output, "o", "screenshot.jpg", "")
	fs.BoolVar(&o.verbose, "v", false, "")
	var rest []string
	for {
		if err := fs.Parse(args); err != nil {
			return o, nil, err
		}
		if fs.NArg() == 0 {
			return o, rest, nil
		}
		rest = append(rest, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

// toolOf maps a command to its tool and arguments.
func toolOf(cmd string, o options, rest []string) (tool string, args map[string]any, err error) {
	args = map[string]any{}
	if o.ps5 != "" {
		args["ps5"] = o.ps5
	}
	need := func(n int, what string) error {
		if len(rest) < n {
			return fmt.Errorf("%s needs %s", cmd, what)
		}
		return nil
	}
	switch cmd {
	case "discover":
		return "ps5_discover", map[string]any{}, nil
	case "psn-link":
		return "ps5_psn_link", map[string]any{}, nil
	case "register":
		args = map[string]any{"host": o.host}
		if o.host == "" {
			return "", nil, errors.New("register needs --host <ip>")
		}
		if o.accountID != "" {
			args["account_id"] = o.accountID
		}
		if o.name != "" {
			args["name"] = o.name
		}
		return "ps5_register", args, nil
	case "status", "wake", "standby", "home", "apps", "screenshot":
		return "ps5_" + cmd, args, nil
	case "press":
		if err := need(1, "at least one button"); err != nil {
			return "", nil, err
		}
		args["buttons"] = rest
		if o.repeat > 0 {
			args["repeat"] = o.repeat
		}
		if o.shot {
			args["screenshot"] = true
		}
		return "ps5_press", args, nil
	case "search", "youtube", "netflix":
		if err := need(1, "the text"); err != nil {
			return "", nil, err
		}
		text := strings.Join(rest, " ")
		switch cmd {
		case "search":
			args["text"] = text
			if o.tab != "" {
				args["tab"] = o.tab
			}
		case "youtube":
			args["query"] = text
		default:
			args["title"] = text
			if o.profile > 0 {
				args["profile"] = o.profile
			}
			if o.profiles > 0 {
				args["profiles"] = o.profiles
			}
		}
		return "ps5_" + cmd, args, nil
	}
	return "", nil, fmt.Errorf("unknown command %q\n%s", cmd, usage)
}

// runCommand runs one tool through an in-memory MCP session, the way the hub does, so the CLI and the hub see the
// same behavior. Questions of a tool (the PIN) are asked on stderr and answered from stdin.
func (a app) runCommand(ctx context.Context, env tools.Env, cmd string, o options, rest []string) error {
	name, args, err := toolOf(cmd, o, rest)
	if err != nil {
		return err
	}
	res, err := a.call(ctx, env, name, args)
	if err != nil {
		return err
	}
	var text string
	for _, c := range res.Content {
		switch c := c.(type) {
		case *mcp.TextContent:
			text += c.Text
		case *mcp.ImageContent:
			if err := os.WriteFile(o.output, c.Data, 0o600); err != nil {
				return err
			}
			text = fmt.Sprintf("Saved %s (%d bytes). ", o.output, len(c.Data)) + text
		}
	}
	if res.IsError {
		return errors.New(text)
	}
	if _, err := fmt.Fprintln(a.out, strings.TrimSpace(text)); err != nil {
		return err
	}
	return nil
}

func (a app) call(ctx context.Context, env tools.Env, name string, args map[string]any) (*mcp.CallToolResult, error) {
	srvT, cliT := mcp.NewInMemoryTransports()
	ss, err := tools.New(env, version).Connect(ctx, srvT, nil)
	if err != nil {
		return nil, err
	}
	defer ss.Close()
	stdin := bufio.NewReader(a.in)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "homie-ps5-cli", Version: version}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			fmt.Fprintln(a.err, req.Params.Message)
		},
		ElicitationHandler: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			return a.answer(req.Params, stdin)
		},
	}).Connect(ctx, cliT, nil)
	if err != nil {
		return nil, err
	}
	defer cs.Close()
	params := &mcp.CallToolParams{Name: name, Arguments: args}
	params.SetProgressToken("cli")
	return cs.CallTool(ctx, params)
}

// answer asks the person a tool's question: it prints the message on stderr and reads the answer, one line from
// stdin, for the first field of the question's form. An empty answer closes the question.
func (a app) answer(p *mcp.ElicitParams, stdin *bufio.Reader) (*mcp.ElicitResult, error) {
	raw, err := json.Marshal(p.RequestedSchema)
	if err != nil {
		return nil, err
	}
	var form struct {
		Required []string `json:"required"`
	}
	if err := json.Unmarshal(raw, &form); err != nil || len(form.Required) == 0 {
		return &mcp.ElicitResult{Action: "decline"}, nil
	}
	fmt.Fprintln(a.err, p.Message)
	fmt.Fprint(a.err, "> ")
	line, _ := stdin.ReadString('\n') // a last line without a newline still counts; EOF leaves it empty
	line = strings.TrimSpace(line)
	if line == "" {
		return &mcp.ElicitResult{Action: "cancel"}, nil
	}
	return &mcp.ElicitResult{Action: "accept", Content: map[string]any{form.Required[0]: line}}, nil
}

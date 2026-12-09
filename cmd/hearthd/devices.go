package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"golang.org/x/term"

	"github.com/lararium-app/lararium/internal/surface"
)

const devicesUsage = `usage: hearthd devices list [--json]
       hearthd devices forget <id>
       hearthd devices forget --all [--yes]`

// forgetAllPhrase is what the operator types to confirm removing every device.
const forgetAllPhrase = "forget all"

// devicesSocketFn sends one DEVICES command to a running hearthd and returns the
// JSON payload of its reply. Injected so the command logic is testable without a
// daemon.
type devicesSocketFn func(args string) ([]byte, error)

// devicesMain is the "hearthd devices" entry point: help, or the command. It
// always exits the process.
func devicesMain(cfgPath string, args []string) {
	if hasHelpFlag(args) {
		devicesHelp(args)
	}
	devicesCmd(cfgPath, args)
}

// devicesCmd implements "hearthd devices": list the paired devices and remove
// one or all of them. It talks to the running daemon over the local control
// socket (the device registry lives in the daemon, so editing files behind its
// back would be overwritten), which is why the daemon must be running.
func devicesCmd(cfgPath string, args []string) {
	sock, err := resolveSocketPath(cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	call := func(a string) ([]byte, error) {
		b, err := surface.DevicesViaSocket(sock, a)
		if errors.Is(err, surface.ErrNotListening) {
			return nil, fmt.Errorf("the daemon is not running or its control socket is unreachable (%s); start it with 'hearthd serve' first", sock)
		}
		return b, err
	}
	os.Exit(runDevices(args, call, os.Stdin, os.Stdout, os.Stderr, term.IsTerminal(int(os.Stdin.Fd()))))
}

// runDevices runs one "hearthd devices" invocation and returns the process exit
// code: 0 success, 1 failure or aborted, 2 usage.
func runDevices(args []string, call devicesSocketFn, in io.Reader, out, errOut io.Writer, interactive bool) int {
	if len(args) == 0 {
		fmt.Fprintln(errOut, devicesUsage)
		return 2
	}
	switch args[0] {
	case "list":
		asJSON := false
		for _, a := range args[1:] {
			if a != "--json" {
				fmt.Fprintln(errOut, devicesUsage)
				return 2
			}
			asJSON = true
		}
		return devicesList(call, out, errOut, asJSON)
	case "forget":
		return devicesForget(args[1:], call, in, out, errOut, interactive)
	default:
		fmt.Fprintln(errOut, devicesUsage)
		return 2
	}
}

func devicesList(call devicesSocketFn, out, errOut io.Writer, asJSON bool) int {
	payload, err := call("list")
	if err != nil {
		fmt.Fprintf(errOut, "hearthd: %v\n", err)
		return 1
	}
	if asJSON {
		fmt.Fprintln(out, string(payload))
		return 0
	}
	var reply surface.DeviceListReply
	if err := json.Unmarshal(payload, &reply); err != nil {
		fmt.Fprintf(errOut, "hearthd: unreadable reply: %v\n", err)
		return 1
	}
	if len(reply.Devices) == 0 {
		fmt.Fprintln(out, "no paired devices")
		return 0
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tSTATE\tLAST SEEN\tREGISTERED")
	for _, d := range reply.Devices {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", d.DeviceID, d.DisplayName, dash(d.State), dash(deref(d.LastSeen)), dash(d.RegisteredAt))
	}
	_ = tw.Flush()
	return 0
}

func devicesForget(args []string, call devicesSocketFn, in io.Reader, out, errOut io.Writer, interactive bool) int {
	var all, yes bool
	var ids []string
	for _, a := range args {
		switch a {
		case "--all":
			all = true
		case "--yes", "-y":
			yes = true
		default:
			if strings.HasPrefix(a, "-") {
				fmt.Fprintln(errOut, devicesUsage)
				return 2
			}
			ids = append(ids, a)
		}
	}
	switch {
	case all && len(ids) > 0, !all && len(ids) != 1, !all && yes:
		fmt.Fprintln(errOut, devicesUsage)
		return 2
	}

	if !all {
		id := ids[0]
		if strings.ContainsAny(id, " \t\r\n") {
			fmt.Fprintln(errOut, "hearthd: invalid device id")
			return 2
		}
		payload, err := call("forget " + id)
		if err != nil {
			fmt.Fprintf(errOut, "hearthd: %v\n", err)
			return 1
		}
		return printForgotten(payload, out, errOut)
	}

	// Remove everything: show exactly what is about to go, then require a typed
	// confirmation (or --yes) — this cuts off every paired phone at once.
	payload, err := call("list")
	if err != nil {
		fmt.Fprintf(errOut, "hearthd: %v\n", err)
		return 1
	}
	var reply surface.DeviceListReply
	if err := json.Unmarshal(payload, &reply); err != nil {
		fmt.Fprintf(errOut, "hearthd: unreadable reply: %v\n", err)
		return 1
	}
	if len(reply.Devices) == 0 {
		fmt.Fprintln(out, "no paired devices")
		return 0
	}
	fmt.Fprintf(out, "This will forget %d paired device(s) and revoke their credentials:\n", len(reply.Devices))
	for _, d := range reply.Devices {
		fmt.Fprintf(out, "  - %s (%s)\n", d.DeviceID, d.DisplayName)
	}
	fmt.Fprintln(out, "Every one loses access until it is enrolled again (hearthd pair create --device).")
	fmt.Fprintln(out, "Credentials made with 'hearthd token create' are not affected.")

	if !yes {
		if !interactive {
			fmt.Fprintln(errOut, "hearthd: refusing to forget all devices without confirmation; re-run with --yes")
			return 2
		}
		fmt.Fprintf(out, "Type %q to continue: ", forgetAllPhrase)
		line, _ := bufio.NewReader(in).ReadString('\n')
		if strings.TrimSpace(line) != forgetAllPhrase {
			fmt.Fprintln(errOut, "hearthd: aborted; nothing was removed")
			return 1
		}
	}

	payload, err = call("forget-all")
	if err != nil {
		// A partial removal is reported with the failure, never hidden by it.
		msg, partial, ok := strings.Cut(err.Error(), " | partial: ")
		fmt.Fprintf(errOut, "hearthd: %s\n", msg)
		if ok {
			_ = printForgotten([]byte(partial), out, errOut)
		}
		return 1
	}
	return printForgotten(payload, out, errOut)
}

func printForgotten(payload []byte, out, errOut io.Writer) int {
	var reply surface.DeviceForgetReply
	if err := json.Unmarshal(payload, &reply); err != nil {
		fmt.Fprintf(errOut, "hearthd: unreadable reply: %v\n", err)
		return 1
	}
	for _, d := range reply.Forgotten {
		fmt.Fprintf(out, "forgot %s (%s): revoked %d credential(s), closed %d live session(s)\n", d.DeviceID, d.DisplayName, d.TokensRevoked, d.SessionsClosed)
	}
	if reply.OrphanTokensRevoked > 0 {
		fmt.Fprintf(out, "revoked %d leftover device credential(s) that no device record owned\n", reply.OrphanTokensRevoked)
	}
	return 0
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func devicesHelp(args []string) {
	switch {
	case hasSubverb(args, "list"):
		fmt.Fprintln(os.Stderr, "usage: hearthd devices list [--json]")
	case hasSubverb(args, "forget"):
		fmt.Fprintln(os.Stderr, "usage: hearthd devices forget <id> | forget --all [--yes]\n\n"+
			"forget <id>    remove one device and revoke its credential\n"+
			"forget --all   remove every paired device (asks you to type \""+forgetAllPhrase+"\"; --yes skips the prompt)")
	default:
		fmt.Fprintln(os.Stderr, devicesUsage)
	}
	os.Exit(0)
}

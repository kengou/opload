// check.go — the `opload check` subcommand: what the program it runs in gets of the
// secrets. Only a shell knows its functions, so the shell hands them over:
// `opload check $(opload-list)`. It reads no secret and asks 1Password nothing.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
)

const reopenText = "Close this program and open it again"

func runCheck(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), `opload check — show how the program it runs in gets your secrets

Run it inside that program, for example a coding agent:

  opload check $(opload-list)

opload-list hands over the functions that the program knows. If the shell does not
find it, the program has none. The check reads no secret.
`)
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return silentError{exit: exitHelp}
		}
		return silentError{exit: exitUsage}
	}

	get := "works, also for a new secret"
	names, agentErr := listedNames()
	if agentErr != nil {
		// The program may have the secrets in its variables all the same.
		get = "does not work: " + printable(agentErr.Error())
		entries, err := loadProfile()
		if err != nil {
			return agentErr
		}
		for _, e := range entries {
			names = append(names, e.Name)
		}
	}
	// The others are neither functions nor variables.
	names = slices.DeleteFunc(names, deniedEnvName)
	if len(names) == 0 {
		return errors.New("there are no secrets on the list; add one in the Opload app or with `opload init`")
	}

	fmt.Fprintf(stdout, "opload get NAME  %s\n", get)
	fmt.Fprintf(stdout, "$(name)          %s\n", functionsText(names, fs.Args()))
	fmt.Fprintf(stdout, "$NAME            %s\n", variablesText(names))
	if agentErr != nil {
		return silentError{exit: exitFailure}
	}
	return nil
}

// listedNames asks the agent, starting one, for the names on its list.
func listedNames() ([]string, error) {
	resp, err := agentCall(agentRequest{Op: agentOpStatus}, true)
	if err != nil {
		return nil, err
	}
	if resp.Status == nil {
		return nil, errors.New("agent returned no status")
	}
	names := make([]string, 0, len(resp.Status.Entries))
	for _, e := range resp.Status.Entries {
		names = append(names, e.Name)
	}
	return names, nil
}

// functionsText compares the functions of a shell with the names of the secrets.
func functionsText(names, functions []string) string {
	if len(functions) == 0 {
		return "no functions here. " + reopenText + ". If they are still missing, it does not load " +
			"them: use $(opload get NAME)"
	}
	var missing []string
	for _, name := range names {
		// The prefix depends on the commands that the shell found when it started.
		name = strings.ToLower(name)
		if !slices.Contains(functions, name) && !slices.Contains(functions, "op_"+name) {
			missing = append(missing, printable(name))
		}
	}
	if len(missing) > 0 {
		return "missing: " + strings.Join(missing, ", ") + ". " + reopenText
	}
	return "works for every secret"
}

func variablesText(names []string) string {
	set := 0
	for _, name := range names {
		if os.Getenv(name) != "" {
			set++
		}
	}
	switch set {
	case len(names):
		return "set for every secret"
	case 0:
		return "not set. A program that you start in a terminal after `opload-warm` has them"
	}
	return fmt.Sprintf("set for %d of %d", set, len(names))
}

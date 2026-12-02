package main

import (
	"os"
	"strings"
	"testing"
)

// THE MARK IS TAKEN OUT OF THE ENVIRONMENT BEFORE ANY COMMAND RUNS (#1255), so a
// billet this one starts cannot write it inside this one's refusal and take its
// lead; main hands it to cli.Main in the Env instead.
func TestMainTakesTheRefusalMarkOutOfTheEnvironmentBeforeAnyCommand(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}

	body := string(src)
	read := strings.Index(body, "mark := os.Getenv(cli.RefusalMarkEnv)")
	unset := strings.Index(body, "_ = os.Unsetenv(cli.RefusalMarkEnv)")
	handed := strings.Index(body, "RefusalMark: mark}")
	run := strings.Index(body, "cli.Main(os.Args[1:], env, commands, os.Exit)")

	if read < 0 || unset < 0 || handed < 0 || run < 0 || read >= unset || unset >= run || handed >= run {
		t.Errorf("main does not read the mark, unset it and hand it to cli.Main before running a command "+
			"(read %d, unset %d, handed %d, run %d)", read, unset, handed, run)
	}
}

// Command acph is a spike: can a small holder process keep an ACP agent alive
// and its conversation exact while the daemon driving it is killed? See README.md.
package main

import (
	"flag"
	"fmt"
	"os"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: acph hold|daemon|fake|fuzz|real|job|launch|matrix|steps ...")
		os.Exit(2)
	}
	args := os.Args[2:]
	var err error
	switch os.Args[1] {
	case "hold":
		err = holdCmd(args[0], args[1:])
	case "daemon":
		fs := flag.NewFlagSet("daemon", flag.ExitOnError)
		dir := fs.String("dir", "", "state directory")
		cwd := fs.String("cwd", "", "the agent's working directory")
		perm := fs.String("perm", "ask", "allow | reject | ask")
		resume := fs.String("resume", "", "session id to load instead of starting one")
		_ = fs.Parse(args)
		err = daemonCmd(*dir, *cwd, *perm, *resume, fs.Args())
	case "fake":
		err = fakeCmd(args)
	case "fuzz":
		err = fuzzCmd(args)
	case "real":
		err = realCmd(args)
	case "job":
		err = jobCmd(args)
	case "launch":
		err = launchCmd(args)
	case "matrix":
		err = matrixCmd(args)
	case "stepjob":
		err = stepJobCmd(args)
	case "steps":
		err = stepsCmd(args)
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "acph:", err)
		os.Exit(1)
	}
}

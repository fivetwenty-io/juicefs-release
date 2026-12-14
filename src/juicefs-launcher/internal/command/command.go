package command

import (
	"bytes"
	"os"
	"os/exec"
)

//go:generate go run github.com/maxbrunsfeld/counterfeiter/v6 -generate
//counterfeiter:generate -o ../../fakes/runner.go . Runner
type Runner interface {
	// Run starts the command with the standard streams of this process.
	Run(string, []string, []string, <-chan os.Signal) error
	// Output starts the command and returns what it writes to standard output.
	// Its standard error goes to the standard error of this process.
	Output(string, []string, []string, <-chan os.Signal) ([]byte, error)
}

type ExecRunner struct{}

func (ExecRunner) Run(path string, args, env []string, signals <-chan os.Signal) error {
	cmd := exec.Command(path, args...)
	cmd.Env, cmd.Stdout, cmd.Stderr = env, os.Stdout, os.Stderr
	return wait(cmd, signals)
}

func (ExecRunner) Output(path string, args, env []string, signals <-chan os.Signal) ([]byte, error) {
	cmd := exec.Command(path, args...)
	var stdout bytes.Buffer
	cmd.Env, cmd.Stdout, cmd.Stderr = env, &stdout, os.Stderr
	err := wait(cmd, signals)
	return stdout.Bytes(), err
}

// wait runs the command, forwards the first signal to it, and returns once it exits.
func wait(cmd *exec.Cmd, signals <-chan os.Signal) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case sig := <-signals:
		_ = cmd.Process.Signal(sig)
		return <-done
	}
}

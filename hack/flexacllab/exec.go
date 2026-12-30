package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/term"
)

type output struct {
	verbose, plain, interactiveTTY bool
	log                            *os.File
}

func closeQuietly(c io.Closer) { _ = c.Close() }

func (l *lab) initOutput(action string, logging bool) error {
	_, noColor := os.LookupEnv("NO_COLOR")
	l.interactiveTTY = term.IsTerminal(2) && term.IsTerminal(1) && os.Getenv("CI") == "" && !noColor && !l.plain
	if !logging {
		return nil
	}
	if err := os.MkdirAll(l.path("logs"), 0700); err != nil {
		return err
	}
	name := l.path("logs/" + time.Now().Format("20060102-150405.000000") + "-" + action + ".log")
	f, err := os.OpenFile(filepath.Clean(name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	l.log = f
	fmt.Fprintln(os.Stderr, "  Log:", name)
	return nil
}

func (o *output) detail(format string, args ...any) {
	line := time.Now().Format(time.RFC3339) + "  " + fmt.Sprintf(format, args...)
	if o.log != nil {
		fmt.Fprintln(o.log, line)
	}
	if o.verbose {
		fmt.Fprintln(os.Stderr, line)
	}
}
func (o *output) heading(s string) {
	if o.interactiveTTY {
		s = "\033[1;36m" + s + "\033[0m"
	}
	fmt.Fprintln(os.Stderr, "\n  "+s)
}
func (o *output) row(label, value string) { fmt.Fprintf(os.Stderr, "    %-30s %s\n", label, value) }
func (o *output) step(label string, fn func() error) error {
	start := time.Now()
	o.detail("start %s", label)
	animated := o.interactiveTTY && !o.verbose
	done, stop := make(chan struct{}), make(chan struct{})
	if animated {
		go func() {
			defer close(done)
			for i := 0; ; i++ {
				fmt.Fprintf(os.Stderr, "\r    %c %-28s %s", "|/-\\"[i%4], label, time.Since(start).Round(time.Second))
				select {
				case <-time.After(150 * time.Millisecond):
				case <-stop:
					return
				}
			}
		}()
	} else if !o.verbose {
		o.row("· "+label, "Working")
	}
	err := fn()
	if animated {
		close(stop)
		<-done
		fmt.Fprint(os.Stderr, "\r\033[K")
	}
	elapsed := time.Since(start).Round(time.Millisecond)
	if err != nil {
		o.detail("failed %s (%s)", label, elapsed)
		return fmt.Errorf("%s: %w", label, err)
	}
	o.row("✓ "+label, elapsed.String())
	o.detail("finished %s (%s)", label, elapsed)
	return nil
}

// Only trace known command verbs. Even stderr can contain access tokens, a
// signed disk URL, or whole Kubernetes objects on validation failure.
func commandName(args []string) string {
	name := filepath.Base(args[0])
	n := 1
	switch name {
	case "az":
		n = 3
	case "podman", "go", "git", "kind", "kubectl", "qemu-img":
		n = 2
	case "sudo":
		if len(args) > 2 {
			return "sudo " + commandName(args[2:])
		}
	case "env":
		if len(args) > 3 && filepath.Base(args[3]) == "kind" {
			return commandName(args[3:])
		}
	}
	if name == "kubectl" && len(args) > 3 && args[1] == "-n" {
		args = append([]string{name}, args[3:]...)
	}
	for _, word := range args[1:min(n, len(args))] {
		if !safeName.MatchString(word) {
			break
		}
		name += " " + word
	}
	return name
}

// Return only static explanations, never interpolated fragments of stderr.
func failureHint(stderr []byte) string {
	for _, hint := range []struct{ match, text string }{
		{"AuthorizationFailed", "check Azure permissions on the lab subscription and group"},
		{"InvalidAuthenticationToken", "refresh your Azure CLI login"},
		{"AADSTS", "refresh your Azure CLI login"},
		{"QuotaExceeded", "check regional VM quota"},
		{"SkuNotAvailable", "check regional VM SKU availability"},
		{"RequestDisallowedByPolicy", "check Azure Policy in this subscription"},
		{"unrecognized arguments", "check CLI and extension versions"},
		{"Host key verification failed", "check the guest identity against the lab known_hosts"},
		{"Permission denied", "check access permissions"},
		{"connection timed out", "check routing and firewall rules"},
		{"no space left on device", "check free space on the host and guest"},
		{"ImagePullBackOff", "check registry access"},
		{"x509:", "check the endpoint certificate and system time"},
		{"no such host", "check DNS resolution"},
		{"centerpivot may only name the Nebraska URL and an app ID of an allowed source", "Centerpivot source rejected by admission"},
		{"only the lab Centerpivot controller can change the update request", "another writer rejected by admission"},
	} {
		if bytes.Contains(stderr, []byte(hint.match)) {
			return hint.text
		}
	}
	return ""
}

func (l *lab) invoke(input io.Reader, dir string, args ...string) ([]byte, error) {
	label := commandName(args)
	start := time.Now()
	l.detail("exec %s", label)
	cmd := exec.CommandContext(l.ctx, args[0], args[1:]...) // #nosec G204 -- explicit executable and argv, no shell
	cmd.Dir = dir
	cmd.Stdin = input
	cmd.Env = append(os.Environ(), "KUBECONFIG="+l.kubeconfig(), "CGO_ENABLED=0", "AZURE_CORE_ONLY_SHOW_ERRORS=true")
	run := l.execute
	if run == nil {
		run = (*exec.Cmd).Output
	}
	out, err := run(cmd)
	code := 0
	if err != nil {
		code = -1
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		}
		err = fmt.Errorf("%s failed (exit %d)", label, code)
		if exit != nil {
			if hint := failureHint(exit.Stderr); hint != "" {
				l.detail("%s: %s", label, hint)
				err = fmt.Errorf("%w: %s", err, hint)
			}
		}
		if code == -1 {
			err = fmt.Errorf("cannot execute %s; check installation and permissions", label)
		}
		if l.ctx.Err() != nil {
			err = l.ctx.Err()
		}
	}
	l.detail("%s exit=%d duration=%s", label, code, time.Since(start).Round(time.Millisecond))
	return out, err
}
func (l *lab) cmd(args ...string) (string, error) { return l.input("", args...) }

func (l *lab) stream(target, remote string, args ...string) error {
	producer := exec.CommandContext(l.ctx, args[0], args[1:]...) // #nosec G204 -- local archive producer, no shell
	pipe, err := producer.StdoutPipe()
	if err != nil {
		return err
	}
	if err = producer.Start(); err != nil {
		return err
	}
	_, err = l.invoke(pipe, "", append(l.sshArgs(target), remote)...)
	_ = pipe.Close()
	if waitErr := producer.Wait(); waitErr != nil && err == nil {
		return fmt.Errorf("%s: %w", commandName(args), waitErr)
	}
	return err
}
func (l *lab) input(in string, args ...string) (string, error) {
	out, err := l.invoke(strings.NewReader(in), "", args...)
	return string(bytes.TrimSpace(out)), err
}
func (l *lab) kubectl(args ...string) (string, error) { return l.kubeInput("", args...) }
func (l *lab) kubeInput(input string, args ...string) (string, error) {
	return l.input(input, append(append([]string{"kubectl"}, args...), "--kubeconfig", l.kubeconfig())...)
}
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
func (l *lab) access() {
	l.heading("Kubernetes access")
	ctx, err := l.kubectl("config", "current-context")
	if err != nil {
		ctx = "Unavailable"
	}
	l.row("Context", ctx)
	l.row("Kubeconfig", l.kubeconfig())
	fmt.Fprintf(os.Stderr, "\n    export KUBECONFIG=%s\n    kubectl get nodes\n", quote(l.kubeconfig()))
}

// flexacllab provisions disposable Azure Container Linux development workers.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/renameio/v2"
	"github.com/spf13/cobra"
)

type selection struct{ Source, Ref, Version, Binary string }

type state struct {
	Owner, Root, Environment, Mode                         string
	Image, Gallery, Location, Build, Subscription, AzureIP string
	Port                                                   int
	TunnelMTU                                              int `json:",omitempty"`
	KindID                                                 string
	ACLUpdates                                             bool `json:",omitempty"`
	Workers                                                int  `json:",omitempty"`
	PeerPort                                               int  `json:",omitempty"`
	Agent                                                  selection
	Expected                                               map[string]string
	Upgraded                                               map[string]selection `json:",omitempty"`
}

type lab struct {
	*state
	ctx                 context.Context
	dir                 string
	source              string
	resolved            selection
	cosi, targetVersion string
	centerpivot         string
	rollback, handoff   bool
	peer                bool
	output
	execute func(*exec.Cmd) ([]byte, error)
}

func randomID(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (l *lab) name() string              { return "facl-" + l.Owner[:10] }
func (l *lab) node(target string) string { return l.target(target) + "-" + l.name() }

// The two guests share the lab owner, cluster, registry and SSH key. A
// worker view scopes local probes (including serving CSR approval) to one VM.
func (l *lab) worker(target string) *lab {
	if target != "peer" {
		return l
	}
	peer := *l
	peer.peer = true
	return &peer
}

func (l *lab) target(t string) string {
	if l.peer && t == "local" {
		return "peer"
	}
	return t
}
func (l *lab) path(name string) string { return filepath.Join(l.dir, name) }
func (l *lab) file(name string) string { return l.path(filepath.Join(l.Owner, name)) }
func (l *lab) kubeconfig() string      { return l.file("kubeconfig") }
func (l *lab) targets() []string {
	if l.Workers == 2 {
		return []string{"local", "peer"}
	}
	if l.Environment == "hybrid" {
		return []string{"azure", "local"}
	}
	return []string{l.Environment}
}

var safeName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
var uuid = regexp.MustCompile(`^[a-fA-F0-9]{8}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{12}$`)

func (l *lab) validate() error {
	if l.Root != l.dir || !regexp.MustCompile(`^[a-f0-9]{32}$`).MatchString(l.Owner) || l.Expected == nil {
		return errors.New("invalid or relocated lab state; use the original state directory")
	}
	if !slices.Contains([]string{"local", "azure", "hybrid"}, l.Environment) {
		return errors.New("choose --environment local, azure or hybrid")
	}
	if l.Mode != "container" && l.Mode != "native" {
		return errors.New("choose --agent-mode container or native")
	}
	if l.Environment == "azure" && l.Image != "" {
		return errors.New("--image supplies a local QEMU disk only")
	}
	if l.ACLUpdates && l.Environment != "local" {
		return errors.New("--acl-updates requires a local kind lab")
	}
	if l.Workers < 0 || l.Workers > 2 || (l.Workers == 2 && (l.Environment != "local" || l.Mode != "container" || !l.ACLUpdates)) {
		return errors.New("two workers require a local container lab with --acl-updates")
	}
	if !safeName.MatchString(l.Gallery) || !safeName.MatchString(l.Location) || !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(l.Build) {
		return errors.New("expected a gallery name, region and explicit numeric ACL version")
	}
	if l.Subscription != "" && !uuid.MatchString(l.Subscription) {
		return errors.New("invalid subscription ID")
	}
	if strings.ContainsAny(l.dir, ",:\r\n") {
		return errors.New("choose a state directory without commas, colons or line breaks for QEMU and Podman mounts")
	}
	if l.Port < 0 || l.Port > 65535 || l.PeerPort < 0 || l.PeerPort > 65535 || l.PeerPort != 0 && (l.Workers != 2 || l.PeerPort == l.Port) {
		return errors.New("invalid saved SSH port")
	}
	if l.TunnelMTU != 0 && (l.Environment != "hybrid" || l.TunnelMTU < 576 || l.TunnelMTU > 9000) {
		return errors.New("--tunnel-mtu requires a hybrid lab and a value from 576 to 9000 (0 for automatic)")
	}
	if l.Mode != "native" && l.Agent.Binary != "" {
		return errors.New("--binary requires --agent-mode native")
	}
	return nil
}

func (l *lab) save() error {
	if err := l.validate(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(l.state, "", "  ")
	if err != nil {
		return err
	}
	return renameio.WriteFile(l.path("state.json"), data, 0600)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := command().ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "flexacllab:", err)
		os.Exit(1)
	}
}

func command() *cobra.Command {
	l := &lab{state: &state{}}
	root := &cobra.Command{Use: "flexacllab", Short: "Develop and test Flex Nodes on Azure Container Linux", SilenceUsage: true, SilenceErrors: true}
	root.CompletionOptions.DisableDefaultCmd = true
	flags := root.PersistentFlags()
	flags.StringVar(&l.dir, "state-dir", ".flexacllab", "private lab directory")
	flags.BoolVarP(&l.verbose, "verbose", "v", false, "show execution details")
	logFile, _ := strconv.ParseBool(os.Getenv("FLEXACLLAB_LOG_FILE"))
	flags.BoolVar(&logFile, "log-file", logFile, "write timestamped execution log")
	flags.BoolVar(&l.plain, "no-color", false, "disable ANSI output")
	var opts state
	for _, spec := range []struct{ use, help string }{
		{"check", "Check lab prerequisites"}, {"up", "Create or resume the lab"}, {"down", "Delete the lab's resources"},
		{"status", "Show workers and Kubernetes access"}, {"kubeconfig", "Print only the absolute kubeconfig path"},
		{"inspect [all|azure|local|peer]", "Inspect workers read-only"}, {"ssh TARGET", "Open an SSH session"}, {"logs TARGET", "Show recent agent and bootstrap journal events"},
		{"start TARGET", "Start a worker"}, {"stop TARGET", "Stop a worker"}, {"upgrade TARGET", "Activate an agent artifact"},
		{"test smoke [TARGET] | lifecycle [GROUP...] | acl-update | centerpivot", "Run smoke, lifecycle or ACL A/B checks"},
	} {
		c := &cobra.Command{Use: spec.use, Short: spec.help, Args: cobra.NoArgs}
		if c.Name() == "test" {
			c.Args = cobra.MinimumNArgs(1)
			c.Long = "Run smoke [all|local|peer|azure], lifecycle [GROUP...] or acl-update [--cosi FILE --target-version VERSION [--handoff] [--rollback]].\nUse centerpivot --centerpivot-source DIR --cosi FILE --target-version VERSION with a disposable two-worker lab.\nLifecycle groups (in execution order): " + strings.Join(lifecycleGroups, ", ")
			c.Flags().StringVar(&l.cosi, "cosi", "", "local KVM COSI for a real A/B update")
			c.Flags().StringVar(&l.centerpivot, "centerpivot-source", "", "Unbounded checkout for the two-worker Centerpivot rollout")
			c.Flags().StringVar(&l.targetVersion, "target-version", "", "exact target IMAGE_VERSION")
			c.Flags().BoolVar(&l.rollback, "rollback", false, "roll back after a successful A/B update")
			c.Flags().BoolVar(&l.handoff, "handoff", false, "inject a failed stage, then switch request writers before retrying")
		} else if strings.Contains(c.Use, "TARGET") {
			c.Args = cobra.ExactArgs(1)
		}
		if c.Name() == "inspect" {
			c.Args = cobra.MaximumNArgs(1)
		}
		f := c.Flags()
		if c.Name() == "check" || c.Name() == "up" {
			f.StringVar(&opts.Environment, "environment", "local", "local, azure or hybrid")
			f.StringVar(&opts.Mode, "agent-mode", "container", "container or native")
			f.BoolVar(&opts.ACLUpdates, "acl-updates", false, "opt into annotation-driven ACL updates at bootstrap")
			f.IntVar(&opts.Workers, "workers", 1, "number of local workers (2 for a Centerpivot lab)")
			f.StringVar(&opts.Image, "image", "", "local ACL qcow2")
			f.StringVar(&opts.Location, "location", "westus2", "Azure region")
			f.IntVar(&opts.TunnelMTU, "tunnel-mtu", 0, "hybrid WireGuard MTU (default: detect on first up)")
			f.StringVar(&opts.Gallery, "gallery", "035db282-f1c8-4ce7-b78f-2a7265d5398c-ACLDEVEL", "shared ACL development gallery")
			f.StringVar(&opts.Build, "acl-version", "3.20261217.13", "pinned ACL gallery build")
		}
		if c.Name() == "up" || c.Name() == "upgrade" || c.Name() == "check" {
			f.StringVar(&opts.Agent.Source, "source", "", "agent checkout (default: current repository)")
			f.StringVar(&opts.Agent.Ref, "ref", "", "Git reference in Azure/AKSFlexNode")
			f.StringVar(&opts.Agent.Version, "version", "", "published release tag")
			f.StringVar(&opts.Agent.Binary, "binary", "", "native linux/amd64 executable")
			c.MarkFlagsMutuallyExclusive("source", "ref", "version", "binary")
		}
		c.RunE = func(cmd *cobra.Command, args []string) error {
			l.ctx = cmd.Context()
			return l.run(cmd, args, opts, logFile)
		}
		root.AddCommand(c)
	}
	return root
}

func (l *lab) run(c *cobra.Command, args []string, opts state, logFile bool) error {
	var err error
	l.dir, err = filepath.Abs(l.dir)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(l.dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(l.dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("--state-dir must be a private directory (0700)")
	}
	lock, err := os.Open(l.dir)
	if err != nil {
		return err
	}
	defer closeQuietly(lock)
	action := c.Name()
	// State is published atomically. Leave diagnostics and interactive SSH
	// available while a long-running provisioning command holds the writer lock.
	switch action {
	case "up", "down", "upgrade", "start", "stop", "test":
		if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			return fmt.Errorf("lock state directory (another command running?): %w", err)
		}
	case "kubeconfig":
		logFile = false
	}
	if err = l.initOutput(action, logFile); err != nil {
		return err
	}
	if l.log != nil {
		defer closeQuietly(l.log)
	}
	for _, p := range []*string{&opts.Image, &opts.Agent.Source, &opts.Agent.Binary} {
		if *p != "" {
			*p, err = filepath.Abs(*p)
			if err != nil {
				return err
			}
		}
	}
	data, err := os.ReadFile(l.path("state.json"))
	switch {
	case errors.Is(err, os.ErrNotExist):
		if action == "down" {
			l.row("Environment", "Absent")
			return nil
		}
		if action != "up" && action != "check" {
			return errors.New("no environment; run flexacllab up first")
		}
		l.state = &opts
		if opts.Workers < 1 {
			return errors.New("--workers must be 1 or 2")
		}
		l.Owner = randomID(16)
		l.Root = l.dir
		l.Expected = map[string]string{}
	case err != nil:
		return err
	default:
		if err = json.Unmarshal(data, l.state); err != nil {
			return fmt.Errorf("read state: %w", err)
		}
		if c.Flags().Changed("acl-updates") && opts.ACLUpdates != l.ACLUpdates {
			return errors.New("--acl-updates differs from the installed configuration; use a fresh lab")
		}
		if c.Flags().Changed("workers") && opts.Workers != max(1, l.Workers) {
			return errors.New("--workers differs from saved state; use a fresh lab")
		}
		for flag, pair := range map[string][2]string{
			"environment": {opts.Environment, l.Environment},
			"agent-mode":  {opts.Mode, l.Mode},
			"image":       {opts.Image, l.Image},
			"location":    {opts.Location, l.Location},
			"gallery":     {opts.Gallery, l.Gallery},
			"acl-version": {opts.Build, l.Build},
		} {
			if c.Flags().Changed(flag) && pair[0] != pair[1] {
				return fmt.Errorf("--%s differs from saved state; use a different --state-dir", flag)
			}
		}
		if action == "up" && opts.Agent != (selection{}) {
			for _, target := range l.targets() {
				if opts.Agent != l.selected(target) {
					return errors.New("use upgrade to change the installed agent")
				}
			}
		}
	}
	if c.Flags().Changed("tunnel-mtu") {
		l.TunnelMTU = opts.TunnelMTU
	}
	if err = l.validate(); err != nil {
		return err
	}
	for _, path := range []string{l.file(""), l.file("ssh"), l.kubeconfig()} {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink in lab state: %s", path)
		}
	}
	if l.Environment != "azure" && l.Image == "" && l.Subscription == "" {
		if info, err := os.Stat(l.cachedImage()); err == nil && info.Mode().IsRegular() {
			l.Image = l.cachedImage()
		}
	}
	if action == "kubeconfig" {
		if _, err = os.Stat(l.kubeconfig()); err != nil {
			return err
		}
		fmt.Fprintln(c.OutOrStdout(), l.kubeconfig())
		return nil
	}
	return l.dispatch(action, args, opts)
}

func (l *lab) dispatch(action string, args []string, opts state) (err error) {
	if l.log != nil {
		defer func() {
			if err != nil {
				err = fmt.Errorf("%w (trace: %s)", err, l.log.Name())
			}
		}()
	}
	l.heading("flexacllab  /  " + l.Environment)
	l.row("Cluster", l.name())
	if l.Environment != "local" {
		l.row("Resource group", l.group())
		l.row("Location", l.Location)
	}
	l.row("Agent", l.Mode)
	if l.TunnelMTU != 0 && action != "check" && action != "up" {
		l.row("WireGuard MTU", strconv.Itoa(l.TunnelMTU))
	}
	switch action {
	case "check", "up":
		if err = l.check(action == "up"); err != nil {
			return err
		}
		if action == "check" {
			return nil
		}
		return l.up()
	case "down":
		return l.down()
	case "status":
		defer l.access()
	case "test":
		if args[0] == "centerpivot" && len(args) == 1 {
			return l.testCenterpivot()
		}
		if l.centerpivot != "" {
			return errors.New("--centerpivot-source requires test centerpivot")
		}
		if l.Workers == 2 && args[0] != "smoke" {
			return errors.New("use test centerpivot or test smoke on a two-worker lab")
		}
		if args[0] == "acl-update" && len(args) == 1 {
			return l.testACLUpdate()
		}
		if l.cosi != "" || l.targetVersion != "" || l.rollback || l.handoff {
			return errors.New("A/B flags require test acl-update")
		}
		if args[0] == "lifecycle" {
			return l.lifecycle(args[1:])
		}
		if args[0] != "smoke" || len(args) > 2 {
			return errors.New("expected test smoke [TARGET], lifecycle [GROUP...], acl-update or centerpivot")
		}
		args = args[1:]
	}
	targets := l.targets()
	if len(args) > 0 && args[0] != "all" {
		if !slices.Contains(targets, args[0]) {
			return fmt.Errorf("choose a worker: %s", strings.Join(targets, ", "))
		}
		targets = args
	} else if action == "ssh" || action == "logs" {
		return errors.New("choose a single worker")
	}
	if action == "upgrade" {
		return l.upgrade(targets, opts.Agent)
	}
	var result error
	for _, t := range targets {
		l := l.worker(t)
		l.heading(l.node(t))
		switch action {
		case "start", "stop":
			err = l.step(action+" worker", func() error { return l.power(t, action == "start") })
		case "ssh":
			return l.interactive(t)
		case "logs":
			return l.logs(t)
		case "status", "inspect":
			err = l.inspect(t, action == "inspect")
		case "test":
			err = l.smoke(t)
		}
		if err != nil {
			result = errors.Join(result, fmt.Errorf("%s: %w", t, err))
		}
	}
	return result
}

func (l *lab) check(provision bool) error {
	l.heading("Prerequisites")
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return errors.New("use a Linux amd64 workstation")
	}
	tools := []string{"podman", "kubectl", "ssh", "ssh-keygen", "tar", "git", "go"}
	if l.ACLUpdates {
		tools = append(tools, "openssl")
	}
	if l.Environment == "local" {
		tools = append(tools, "sudo", "kind", "ip", "nsenter", "iptables")
	}
	if l.Environment != "azure" {
		tools = append(tools, "qemu-img", "qemu-system-x86_64")
		kvm, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
		if err != nil {
			return err
		}
		_ = kvm.Close()
		if _, _, err = firmware(); err != nil {
			return err
		}
		if l.Image != "" {
			if _, err = os.Stat(l.Image); err != nil {
				return err
			}
		}
	}
	if l.Environment == "hybrid" {
		tools = append(tools, "rpm2cpio", "ip")
	}
	if l.Agent.Version != "" {
		tools = append(tools, "gh")
	}
	if l.Environment != "local" || l.Image == "" && provision {
		tools = append(tools, "az")
	}
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			return err
		}
	}
	if _, err := l.cmd("podman", "info"); err != nil {
		return err
	}
	if l.Environment == "local" {
		if _, err := l.cmd("sudo", "-n", "podman", "info"); err != nil {
			return fmt.Errorf("rootful Podman needs noninteractive sudo: %w", err)
		}
	}
	l.row("Development tools", "Ready")
	if l.Environment == "hybrid" {
		if l.TunnelMTU == 0 {
			mtu, err := l.detectMTU()
			if err != nil {
				return fmt.Errorf("detect WireGuard MTU (or specify --tunnel-mtu): %w", err)
			}
			l.TunnelMTU = mtu
		}
		l.row("WireGuard MTU", strconv.Itoa(l.TunnelMTU))
	}
	if l.Image != "" {
		if _, err := l.cmd("qemu-img", "info", "-f", "qcow2", l.Image); err != nil {
			return fmt.Errorf("check the ACL qcow2 image: %w", err)
		}
		l.row("ACL image", filepath.Base(l.Image))
	}
	if l.Environment == "local" && (l.Image != "" || !provision) {
		if l.Image == "" {
			l.row("ACL image", "Supply --image or use Azure export")
		}
		return nil
	}
	return l.checkAzure()
}

func (l *lab) up() error {
	if err := l.save(); err != nil {
		return err
	}
	if err := os.MkdirAll(l.file("ssh"), 0700); err != nil {
		return err
	}
	// Protect the key and kubeconfig even if a custom state directory lives
	// in a checkout with no ignore rule for it.
	if err := os.WriteFile(l.file(".gitignore"), []byte("*\n"), 0600); err != nil {
		return err
	}
	// Resolve once, so the installer, controller and agent come from one tree
	// even if a branch moves while the lab is being created.
	if err := l.resolveSource(l.Agent); err != nil {
		return err
	}
	key := l.file("ssh/key")
	if _, err := os.Stat(key); errors.Is(err, os.ErrNotExist) {
		if _, err = l.cmd("ssh-keygen", "-q", "-t", "rsa", "-b", "3072", "-N", "", "-f", key); err != nil {
			return err
		}
	}
	if l.Environment != "local" || l.Image == "" {
		if err := l.step("Azure resource group", l.ensureGroup); err != nil {
			return err
		}
	}
	if l.Environment != "azure" && l.Image == "" {
		if err := l.step("ACL image", l.exportImage); err != nil {
			return err
		}
	}
	if l.Environment == "local" {
		if err := l.step("kind and Flex controller", l.kindUp); err != nil {
			return err
		}
	} else if err := l.step("AKS and FlexNodes pool", l.aksUp); err != nil {
		return err
	}
	artifacts := map[selection]artifact{}
	for _, t := range l.targets() {
		l := l.worker(t)
		l.heading(l.node(t))
		sel := l.selected(t)
		if err := l.resolveSource(sel); err != nil {
			return err
		}
		if err := l.step("Virtual machine", func() error {
			if t == "azure" {
				return l.azureVM()
			}
			return l.startVM()
		}); err != nil {
			return err
		}
		if err := l.step("SSH", func() error { return l.waitSSH(t) }); err != nil {
			return err
		}
		if t == "local" && l.Environment == "hybrid" {
			if err := l.step("Azure Arc", l.arc); err != nil {
				return err
			}
		}
		service, err := l.remote(t, "systemctl show aks-flex-node-agent -p ActiveState --value")
		if err != nil {
			return fmt.Errorf("check agent service on %s: %w", t, err)
		}
		if service != "active" && service != "activating" {
			a := artifacts[sel]
			if a.id == "" {
				if err = l.step("Prepare agent", func() error { return l.prepare(sel, &a) }); err != nil {
					return err
				}
				artifacts[sel] = a
			}
			if err = l.step("Bootstrap", func() error { return l.install(t, a) }); err != nil {
				return err
			}
		}
		if err := l.step("Worker registration", func() error { return l.ready(t) }); err != nil {
			return err
		}
	}
	l.row("✓ Environment", fmt.Sprintf("Ready · %d/%d workers", len(l.targets()), len(l.targets())))
	l.access()
	return nil
}

func (l *lab) down() error {
	if l.Subscription != "" {
		if _, err := l.ownedGroup(); err != nil {
			return err
		}
	}
	// A local cleanup failure should not strand an owned, billable group.
	// Keep state until both sides succeed so a failed down can be retried.
	err := l.downLocal()
	if l.Subscription != "" {
		err = errors.Join(err, l.step("Remove Azure resource group", l.deleteGroup))
	}
	if err != nil {
		return err
	}
	if err := os.RemoveAll(l.file("")); err != nil {
		return err
	}
	if err := os.Remove(l.path("state.json")); err != nil {
		return err
	}
	l.row("Environment", "Removed")
	return nil
}

func (l *lab) downLocal() error {
	if l.Workers == 2 {
		if err := l.removeNebraska(); err != nil {
			return fmt.Errorf("remove lab Nebraska: %w", err)
		}
		if err := l.worker("peer").stopVM(); err != nil {
			return err
		}
	}
	if l.Environment != "azure" {
		if err := l.stopVM(); err != nil {
			return err
		}
	}
	if l.Environment == "local" {
		if err := l.kindDown(); err != nil {
			return err
		}
	}
	if l.Mode == "container" {
		id, err := l.registryID()
		if err != nil {
			return err
		}
		if id != "" {
			if _, err = l.cmd("podman", "rm", "-f", "--volumes", id); err != nil {
				return err
			}
		}
	}
	return nil
}

func (l *lab) wait(d time.Duration, probe func() error) error {
	deadline := time.Now().Add(d)
	for {
		err := probe()
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out after %s: %w", d, err)
		}
		select {
		case <-l.ctx.Done():
			return l.ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

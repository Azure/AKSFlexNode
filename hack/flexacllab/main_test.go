package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func newTestLab(t *testing.T) *lab {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "Phil's lab $(false)")
	l := &lab{dir: dir, ctx: t.Context(), state: &state{Root: dir, Environment: "local", Owner: randomID(16), Mode: "container", Expected: map[string]string{}, Gallery: "test", Location: "westus2", Build: "3.20261027.1"}}
	if err := os.MkdirAll(l.file("ssh"), 0700); err != nil {
		t.Fatal(err)
	}
	l.execute = func(c *exec.Cmd) ([]byte, error) {
		t.Fatalf("unexpected command: %s", commandName(c.Args))
		return nil, nil
	}
	return l
}

func TestOwnership(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, tag, exists   string
		wantErr, wantDelete bool
	}{
		{"missing", "", "false", false, false}, {"owner", "self", "true", false, true}, {"foreign", "other", "true", true, false}, {"missing tag", "", "true", true, false}, {"unknown", "", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l := newTestLab(t)
			l.Subscription = zeroID
			deleted := false
			l.execute = func(cmd *exec.Cmd) ([]byte, error) {
				if !slices.Contains(cmd.Args, l.Subscription) || !slices.Contains(cmd.Args, l.group()) {
					t.Fatal("not scoped to original subscription and group")
				}
				switch cmd.Args[2] {
				case "exists":
					return []byte(tc.exists), nil
				case "show":
					if tc.tag == "self" {
						return []byte(l.Owner), nil
					}
					return []byte(tc.tag), nil
				case "delete":
					deleted = true
					return nil, nil
				}
				t.Fatal("unexpected Azure command")
				return nil, nil
			}
			err := l.deleteGroup()
			if (err != nil) != tc.wantErr || deleted != tc.wantDelete {
				t.Fatalf("deleted=%v, err=%v", deleted, err)
			}
		})
	}
}

func TestTeardown(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		foreign bool
	}{{"already stopped", false}, {"replaced kind container", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l := newTestLab(t)
			l.KindID = "original"
			if err := l.save(); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{"logs", "images", "unrelated"} {
				if err := os.Mkdir(l.path(path), 0700); err != nil {
					t.Fatal(err)
				}
			}
			l.execute = func(c *exec.Cmd) ([]byte, error) {
				if slices.Contains(c.Args, "-C") {
					return nil, errors.New("rule absent")
				}
				if !slices.Contains(c.Args, "ps") {
					t.Fatalf("unexpected mutation: %s", commandName(c.Args))
				}
				if tc.foreign {
					return []byte("replacement"), nil
				}
				return nil, nil
			}
			if err := l.down(); (err != nil) != tc.foreign {
				t.Fatalf("down: %v", err)
			}
			for _, name := range []string{"logs", "images", "unrelated"} {
				if _, err := os.Stat(l.path(name)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := os.Stat(l.path("state.json")); (err == nil) != tc.foreign {
				t.Fatalf("incorrect state retention: %v", err)
			}
			if !tc.foreign {
				cmd := command()
				cmd.SetArgs([]string{"down", "--state-dir", l.dir})
				if err := cmd.ExecuteContext(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestKubeconfig(t *testing.T) {
	t.Parallel()
	l := newTestLab(t)
	if err := l.save(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.kubeconfig(), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	shell := exec.CommandContext(t.Context(), "sh", "-c", `export KUBECONFIG=`+quote(l.kubeconfig())+`; printf %s "$KUBECONFIG"`)
	if out, err := shell.Output(); err != nil || string(out) != l.kubeconfig() {
		t.Fatalf("shell export: %q %v", out, err)
	}
	cmd := command()
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"kubeconfig", "--state-dir", l.dir, "--log-file", "-v"})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if stdout.String() != l.kubeconfig()+"\n" {
		t.Fatalf("unexpected stdout %q", stdout.String())
	}
	l.execute = func(c *exec.Cmd) ([]byte, error) {
		if !slices.Contains(c.Env, "KUBECONFIG="+l.kubeconfig()) || !slices.Contains(c.Args, "--kubeconfig") || !slices.Contains(c.Args, l.kubeconfig()) {
			t.Fatal("kubectl did not use lab kubeconfig")
		}
		return nil, nil
	}
	if _, err := l.kubectl("get", "nodes"); err != nil {
		t.Fatal(err)
	}
}

func TestSensitiveOutput(t *testing.T) {
	t.Parallel()
	for _, failed := range []bool{false, true} {
		t.Run(fmt.Sprintf("failure=%v", failed), func(t *testing.T) {
			t.Parallel()
			l := newTestLab(t)
			l.verbose = true
			if err := l.initOutput("up", true); err != nil {
				t.Fatal(err)
			}
			const secret = "DO_NOT_LOG_access_token"
			l.execute = func(cmd *exec.Cmd) ([]byte, error) {
				data, _ := io.ReadAll(cmd.Stdin)
				if !strings.Contains(string(data), secret) {
					t.Fatal("missing private input")
				}
				if failed {
					return nil, errors.New("https://storage/?sig=" + secret)
				}
				return []byte(secret), nil
			}
			_, err := l.input(secret, "ssh", "core@localhost", "sudo "+secret)
			if failed != (err != nil) || strings.Contains(fmt.Sprint(err), secret) {
				t.Fatal("invalid error handling")
			}
			if err = l.log.Close(); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(l.log.Name())
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(data, []byte(secret)) || !bytes.Contains(data, []byte("ssh exit=")) || !bytes.Contains(data, []byte("duration=")) {
				t.Fatal("unsafe or missing diagnostics")
			}
		})
	}
}

func TestStateValidation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		change func(*lab)
	}{
		{"directory traversal", func(l *lab) { l.Owner = "../other" }}, {"relocated", func(l *lab) { l.Root += "-copy" }}, {"unknown mode", func(l *lab) { l.Mode = "nspawn" }}, {"moving version", func(l *lab) { l.Build = "latest" }}, {"binary container", func(l *lab) { l.Agent.Binary = "agent" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l := newTestLab(t)
			tc.change(l)
			if err := l.save(); err == nil {
				t.Fatal("accepted invalid state")
			}
		})
	}
}

func TestInterruptedKindCreate(t *testing.T) {
	t.Parallel()
	for _, owned := range []bool{true, false} {
		t.Run(fmt.Sprintf("owned=%t", owned), func(t *testing.T) {
			t.Parallel()
			l := newTestLab(t)
			id := strings.Repeat("a", 64)
			l.execute = func(c *exec.Cmd) ([]byte, error) {
				switch c.Args[3] {
				case "ps":
					return []byte(id), nil
				case "inspect":
					if owned {
						return []byte(l.file("kind-owner")), nil
					}
					return []byte("/other/kind-owner"), nil
				default:
					t.Fatal("unexpected mutation during discovery")
					return nil, nil
				}
			}
			for range 2 {
				exists, err := l.kindExists()
				if exists != owned || (err == nil) != owned || (l.KindID == id) != owned {
					t.Fatalf("exists=%v err=%v saved=%q", exists, err, l.KindID)
				}
			}
		})
	}
}

func TestMachineOperationUpgrade(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"Complete", "Failed"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			l := newTestLab(t)
			a := artifact{repository: "ghcr.io/azure/aks-flex-node-agent:v1.0.0", id: "sha256:" + strings.Repeat("a", 64)}
			created := false
			l.execute = func(c *exec.Cmd) ([]byte, error) {
				if c.Args[0] != "kubectl" {
					t.Fatal("unexpected native activation")
				}
				switch c.Args[1] {
				case "create":
					var request struct {
						Spec struct {
							MachineRef, OperationKind string
							Parameters                map[string]string
						}
					}
					if err := json.NewDecoder(c.Stdin).Decode(&request); err != nil {
						t.Fatal(err)
					}
					p := request.Spec.Parameters
					if request.Spec.MachineRef != l.node("local") || request.Spec.OperationKind != "AgentUpgrade" || p["downloadURL"] != "oci://"+a.repository || p["sha256"] != strings.TrimPrefix(a.id, "sha256:") {
						t.Fatal("incorrect MachineOperation")
					}
					created = true
					return nil, nil
				case "get":
					return []byte(phase), nil
				}
				t.Fatal("unexpected command")
				return nil, nil
			}
			if err := l.upgradeContainer("local", a); !created || (err == nil) != (phase == "Complete") {
				t.Fatalf("created=%v err=%v", created, err)
			}
		})
	}
}

func TestProjectedMachine(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, id, agentPool string
		ok                  bool
	}{{"associated", "arm-id", pool, true}, {"unrelated", "another", pool, false}, {"wrong pool", "arm-id", "pool2", false}, {"missing", "", pool, false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l := newTestLab(t)
			l.Environment = "azure"
			l.Subscription = zeroID
			l.execute = func(c *exec.Cmd) ([]byte, error) {
				if c.Args[0] == "az" {
					return []byte("ARM-ID"), nil
				}
				return fmt.Appendf(nil, `{"metadata":{"annotations":{"kubernetes.azure.com/aks-machine-resource-id":%q},"labels":{"kubernetes.azure.com/aks-agent-pool":%q}}}`, tc.id, tc.agentPool), nil
			}
			if err := l.registration("azure"); (err == nil) != tc.ok {
				t.Fatalf("registration: %v", err)
			}
		})
	}
}

func TestArcConnection(t *testing.T) {
	t.Parallel()
	for _, existing := range []string{"", "owned", "foreign"} {
		t.Run("initial="+existing, func(t *testing.T) {
			t.Parallel()
			l := newTestLab(t)
			l.Environment = "hybrid"
			l.Subscription = zeroID
			if err := l.initOutput("up", true); err != nil {
				t.Fatal(err)
			}
			defer closeQuietly(l.log)
			const secret = "arc-onboarding-test-value"
			current := existing
			connects := 0
			l.execute = func(cmd *exec.Cmd) ([]byte, error) {
				args := strings.Join(cmd.Args, " ")
				if strings.Contains(args, secret) {
					t.Fatal("token in argv")
				}
				switch {
				case strings.Contains(args, "test -x "+arcBin):
					return nil, nil
				case strings.Contains(args, "show --json"):
					id := current
					if current == "owned" {
						id = "/subscriptions/" + zeroID + "/resourceGroups/" + l.group() + "/providers/Microsoft.HybridCompute/machines/" + l.node("local")
					}
					return fmt.Appendf(nil, `{"resourceId":%q}`, id), nil
				case strings.Contains(args, "account get-access-token"):
					return fmt.Appendf(nil, `{"accessToken":%q,"tenant":"test"}`, secret), nil
				case strings.Contains(args, "connect --config"):
					var cfg map[string]string
					if err := json.NewDecoder(cmd.Stdin).Decode(&cfg); err != nil || cfg["access-token"] != secret || cfg["resource-name"] != l.node("local") {
						t.Fatal("missing scoped onboarding config on stdin")
					}
					connects++
					current = "owned"
					return nil, nil
				case strings.Contains(args, "resource show"), strings.Contains(args, "role assignment list"):
					return []byte(zeroID), nil
				default:
					t.Fatal("unexpected Azure or guest operation")
					return nil, nil
				}
			}
			for range 2 {
				if err := l.arc(); (err != nil) != (existing == "foreign") {
					t.Fatalf("arc: %v", err)
				}
			}
			if (existing == "" && connects != 1) || (existing != "" && connects != 0) {
				t.Fatalf("connects=%d", connects)
			}
			trace, err := os.ReadFile(l.log.Name())
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(trace, []byte(secret)) {
				t.Fatal("secret in trace")
			}
		})
	}
}

func TestSignedDownloadError(t *testing.T) {
	t.Parallel()
	l := newTestLab(t)
	const secret = "private-value"
	_, err := l.fetch("https://[invalid/?sig="+secret, "")
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatal("signed URL error not redacted")
	}
}

func TestTunnelMTU(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		link, want int
	}{
		{"WSL", 1280, 1200}, {"VPN", 1360, 1280}, {"ethernet", 1500, 1280}, {"minimum", 656, 576}, {"too small", 655, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := tunnelMTU(tc.link)
			if got != tc.want || (err != nil) != (tc.want == 0) {
				t.Fatalf("got %d, %v", got, err)
			}
		})
	}
}

func TestAzureCLIVersions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		cli, preview string
		ok           bool
	}{
		{"2.90.0", "22.0.0b8", true}, {"2.89.1", "22.0.0b12", false},
		{"2.91.0", "22.0.0b7", false}, {"2.91.0", "22.0.0b17", true},
		{"2.91.0", "22.0.0", true}, {"2.90.0", "", false},
	} {
		t.Run(tc.cli+"/"+tc.preview, func(t *testing.T) {
			t.Parallel()
			if supportedAzureCLI(tc.cli, tc.preview) != tc.ok {
				t.Fatal("incorrect CLI compatibility result")
			}
		})
	}
}

func TestLocalMachineApplied(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"", "1", "2"} {
		t.Run("version="+version, func(t *testing.T) {
			t.Parallel()
			l := newTestLab(t)
			l.execute = func(c *exec.Cmd) ([]byte, error) {
				if c.Args[0] == "kubectl" {
					return fmt.Appendf(nil, `{"name":%q,"properties":{"eTag":"2"}}`, l.node("local")), nil
				}
				return []byte(version), nil
			}
			if err := l.registration("local"); (err == nil) != (version == "2") {
				t.Fatalf("unexpected registration result: %v", err)
			}
		})
	}
}

func TestPIDReuse(t *testing.T) {
	t.Parallel()
	l := newTestLab(t)
	if err := os.WriteFile(l.file("qemu.pid"), fmt.Appendf(nil, "%d\n", os.Getpid()), 0600); err != nil {
		t.Fatal(err)
	}
	if pid, err := l.vmPID(); err == nil || pid != 0 {
		t.Fatal("unrelated process accepted as lab VM")
	}
}

func TestKubeconfigWhileLocked(t *testing.T) {
	t.Parallel()
	l := newTestLab(t)
	if err := l.save(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.kubeconfig(), nil, 0600); err != nil {
		t.Fatal(err)
	}
	lock, err := os.Open(l.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"kubeconfig", "down"} {
		cmd := command()
		cmd.SetOut(io.Discard)
		cmd.SetArgs([]string{action, "--state-dir", l.dir})
		err = cmd.ExecuteContext(t.Context())
		if (err == nil) != (action == "kubeconfig") {
			t.Fatalf("%s while locked: %v", action, err)
		}
	}
}

func TestRepeatedUpgrade(t *testing.T) {
	t.Parallel()
	l := newTestLab(t)
	l.Agent = selection{Version: "v0.5.0"}
	l.resolved = l.Agent
	l.source = l.file("checkout")
	digest := "sha256:" + strings.Repeat("c", 64)
	ref := "ghcr.io/azure/aks-flex-node-agent:" + l.Agent.Version + "@" + digest
	l.execute = func(c *exec.Cmd) ([]byte, error) {
		args := strings.Join(c.Args, " ")
		switch {
		case strings.HasPrefix(args, "gh release view"), strings.Contains(args, "containers info"):
			return []byte(ref), nil
		case strings.Contains(args, "systemctl is-active"), strings.HasPrefix(args, "kubectl wait"):
			return nil, nil
		case strings.Contains(args, "get csr"):
			return []byte(`{"items":[]}`), nil
		case strings.Contains(args, "/proxy/healthz"):
			return []byte("ok"), nil
		case strings.Contains(args, "get cm/aks-flex-machines"):
			return fmt.Appendf(nil, `{"name":%q,"properties":{"eTag":"1"}}`, l.node("local")), nil
		case strings.Contains(args, "appliedSettingsVersion"):
			return []byte("1"), nil
		default:
			t.Fatalf("already current: unexpected %s", commandName(c.Args))
			return nil, nil
		}
	}
	for range 2 {
		if err := l.upgrade(l.targets(), l.Agent); err != nil {
			t.Fatal(err)
		}
		if l.Expected["local"] != digest {
			t.Fatal("wrong saved manifest")
		}
	}
}

func TestHybridSourceSelection(t *testing.T) {
	t.Parallel()
	l := newTestLab(t)
	l.Environment = "hybrid"
	l.Agent = selection{Source: t.TempDir()}
	l.Upgraded = map[string]selection{"azure": {Source: t.TempDir()}}
	for _, sel := range []selection{l.Agent, l.Upgraded["azure"]} {
		if err := os.Mkdir(filepath.Join(sel.Source, "scripts"), 0700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"go.mod", "scripts/bootstrap.sh", "scripts/aks-flex-node-agent-container.bu"} {
			if err := os.WriteFile(filepath.Join(sel.Source, name), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, target := range []string{"local", "azure", "local"} {
		if err := l.resolveSource(l.selected(target)); err != nil {
			t.Fatal(err)
		}
		if l.source != l.selected(target).Source {
			t.Fatal("installer checkout belongs to another worker")
		}
	}
}

func TestHybridCleanupAfterLocalFailure(t *testing.T) {
	t.Parallel()
	l := newTestLab(t)
	l.Environment = "hybrid"
	l.Subscription = zeroID
	if err := l.save(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.file("qemu.pid"), []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	deleted := false
	l.execute = func(c *exec.Cmd) ([]byte, error) {
		switch strings.Join(c.Args[:3], " ") {
		case "az group exists":
			return []byte("true"), nil
		case "az group show":
			return []byte(l.Owner), nil
		case "az group delete":
			deleted = true
			return nil, nil
		default:
			t.Fatalf("unexpected cleanup: %s", commandName(c.Args))
			return nil, nil
		}
	}
	if err := l.down(); err == nil || !deleted {
		t.Fatalf("expected local error and group deletion: %v, deleted=%v", err, deleted)
	}
	if _, err := os.Stat(l.path("state.json")); err != nil {
		t.Fatal("lost retry state")
	}
}

func TestArcBootstrapFailure(t *testing.T) {
	t.Parallel()
	l := newTestLab(t)
	l.Environment = "hybrid"
	l.Subscription = zeroID
	var inputs string
	l.execute = func(c *exec.Cmd) ([]byte, error) {
		if c.Args[0] != "ssh" {
			t.Fatal("unexpected operation after failed bootstrap")
		}
		cmd := c.Args[len(c.Args)-1]
		if strings.Contains(cmd, "bootstrap.env") {
			data, err := io.ReadAll(c.Stdin)
			if err != nil {
				t.Fatal(err)
			}
			inputs = string(data)
		}
		if strings.Contains(cmd, "systemctl enable") {
			return nil, errors.New("service scheduled a retry")
		}
		return nil, nil
	}
	err := l.install("local", artifact{id: "sha256:" + strings.Repeat("a", 64), repository: "ghcr.io/azure/aks-flex-node-agent:v0.5.0"})
	if err == nil || !strings.Contains(err.Error(), "Identity not found") {
		t.Fatalf("expected Arc identity diagnostic, got %v", err)
	}
	if !strings.Contains(inputs, "AKS_FLEX_NODE_AUTH=arc\n") || !strings.Contains(inputs, "AKS_FLEX_NODE_FETCH_BOOTSTRAP_DATA=true\n") || strings.Contains(inputs, "IDENTITY_ENDPOINT") {
		t.Fatal("expected production Arc bootstrap inputs")
	}
	if _, err := os.Stat(l.path("state.json")); err != nil {
		t.Fatalf("failed lab should retain state: %v", err)
	}
}

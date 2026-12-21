package main

import (
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestLifecycleGroups(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		args, want []string
		invalid    bool
	}{
		{"full suite", nil, []string{"container", "cluster", "repave", "nodereboot", "machines", "upgrade", "agentreset", "reset", "deletion"}, false},
		{"supply only once in dependency order", []string{"deletion", "repave", "repave"}, []string{"repave", "deletion"}, false},
		{"typo before destructive operation", []string{"reset", "reboot"}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := selectGroups(tc.args)
			if (err != nil) != tc.invalid || !slices.Equal(got, tc.want) {
				t.Fatalf("groups=%v, err=%v", got, err)
			}
		})
	}
}

func TestLifecycleScope(t *testing.T) {
	t.Parallel()
	for _, env := range []string{"local", "hybrid", "azure"} {
		t.Run(env, func(t *testing.T) {
			t.Parallel()
			l := newTestLab(t)
			l.Environment = env
			if env == "local" {
				l.Mode = "native"
			}
			if err := l.lifecycle([]string{"deletion"}); err == nil {
				t.Fatal("accepted an unsupported lab")
			}
		})
	}
}

func TestLifecycleOperation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		kind, phase, reason, result string
		accept                      bool
	}{
		{"NodeReboot", "Complete", "", "Complete|Succeeded", true},
		{"AgentReset", "Complete", "", "Failed|ExecutionFailed", false},
		{"AgentUpgrade", "Failed", "InvalidParameters", "Failed|ExecutionFailed", false},
		{"AgentUpgrade", "Failed", "InvalidParameters", "Failed|InvalidParameters", true},
		{"AgentUpgrade", "Failed", "", "Complete|Succeeded", false},
	} {
		t.Run(tc.kind+"/"+tc.result, func(t *testing.T) {
			t.Parallel()
			l := newTestLab(t)
			var name string
			l.execute = func(c *exec.Cmd) ([]byte, error) {
				switch c.Args[1] {
				case "create":
					var op struct {
						Metadata struct{ Name string }
						Spec     struct{ MachineRef, OperationKind string }
					}
					if err := json.NewDecoder(c.Stdin).Decode(&op); err != nil {
						t.Fatal(err)
					}
					if op.Spec.MachineRef != l.node("local") || op.Spec.OperationKind != tc.kind {
						t.Fatal("operation addressed to wrong worker or handler")
					}
					name = op.Metadata.Name
					return nil, nil
				case "get":
					if name == "" || !slices.Contains(c.Args, name) {
						t.Fatal("looked up another operation")
					}
					return []byte(tc.result), nil
				}
				t.Fatal("unexpected command")
				return nil, nil
			}
			if err := l.operation("local", tc.kind, nil, tc.phase, tc.reason); (err == nil) != tc.accept {
				t.Fatalf("operation: %v", err)
			}
		})
	}
}

func TestArcFixtureGuardAndCleanup(t *testing.T) {
	t.Parallel()
	for _, existing := range []bool{false, true} {
		name := "restart fails"
		if existing {
			name = "existing Arc files"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newTestLab(t)
			var created, cleaned bool
			l.execute = func(c *exec.Cmd) ([]byte, error) {
				input, err := io.ReadAll(c.Stdin)
				if err != nil {
					t.Fatal(err)
				}
				switch {
				case strings.Contains(string(input), "test ! -e /opt/azcmagent"):
					if existing {
						return nil, errors.New("already present")
					}
				case strings.Contains(string(input), "install -D"):
					created = true
				case strings.Contains(c.Args[len(c.Args)-1], "restart"):
					return nil, errors.New("restart failed")
				case strings.Contains(string(input), "rm -f /opt/azcmagent/bin/himds"):
					cleaned = true
				default:
					t.Fatal("unexpected command")
				}
				return nil, nil
			}
			if err := l.arcMounts(); err == nil || created == existing || cleaned != created {
				t.Fatalf("created=%v cleaned=%v err=%v", created, cleaned, err)
			}
		})
	}
}

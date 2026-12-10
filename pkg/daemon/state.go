package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/Azure/AKSFlexNode/pkg/aksmachine"
	"github.com/Azure/AKSFlexNode/pkg/config"
	"github.com/Azure/AKSFlexNode/pkg/utils/utilio"
	agentconfig "github.com/Azure/unbounded/pkg/agent/config"
	"github.com/Azure/unbounded/pkg/agent/goalstates"
	"github.com/Azure/unbounded/pkg/agent/isolation"
)

const (
	stateFileMode = 0o600
	stateFileName = "daemon-state.json"
)

// State records the last safely applied AKS machine goal and the previous
// known-good goal needed for rollback-oriented reconciliation.
type State struct {
	Isolation  isolation.Mode           `json:"isolation,omitempty"`
	NodeConfig *agentconfig.AgentConfig `json:"nodeConfig,omitempty"`

	AppliedSettingsVersion    string `json:"appliedSettingsVersion,omitempty"`
	AppliedKubernetesVersion  string `json:"appliedKubernetesVersion,omitempty"`
	PreviousSettingsVersion   string `json:"previousSettingsVersion,omitempty"`
	PreviousKubernetesVersion string `json:"previousKubernetesVersion,omitempty"`
	ActiveMachine             string `json:"activeMachine,omitempty"`
}

type activeMachine struct {
	Name  string
	State *State
}

type saveStateTask struct {
	store stateStore
	state *State
}

func (t *saveStateTask) Name() string { return "save-daemon-state" }

func (t *saveStateTask) Do(ctx context.Context) error {
	if t.state == nil {
		return fmt.Errorf("daemon state is nil")
	}
	if t.store == nil {
		return fmt.Errorf("state store is nil")
	}
	if err := t.store.Save(ctx, t.state); err != nil {
		return fmt.Errorf("save daemon state: %w", err)
	}
	return nil
}

func SeededState(goal aksmachine.GoalState) *State {
	return &State{
		AppliedSettingsVersion:   goal.SettingsVersion,
		AppliedKubernetesVersion: goal.KubernetesVersion,
		ActiveMachine:            goalstates.NSpawnMachineKube1,
	}
}

func validActiveMachine(machine string) bool {
	return machine == goalstates.NSpawnMachineKube1 || machine == goalstates.NSpawnMachineKube2
}

func activeMachineFromStore(ctx context.Context, store stateStore) (*activeMachine, error) {
	state, err := store.Load(ctx)
	if err != nil {
		return nil, err
	}
	if state == nil {
		return nil, fmt.Errorf("daemon state is missing active machine")
	}
	if !validActiveMachine(state.ActiveMachine) {
		return nil, fmt.Errorf("daemon state active machine %q is invalid", state.ActiveMachine)
	}
	return &activeMachine{Name: state.ActiveMachine, State: state}, nil
}

type stateStore interface {
	Load(ctx context.Context) (*State, error)
	Save(ctx context.Context, state *State) error
	Delete(ctx context.Context) error
}

func NewFileStateStore() (*fileStateStore, error) {
	return newFileStateStore("")
}

type fileStateStore struct {
	path string
}

func newFileStateStore(path string) (*fileStateStore, error) {
	if path == "" {
		path = filepath.Join(config.ConfigDir, stateFileName)
	}
	return &fileStateStore{path: path}, nil
}

func (s *fileStateStore) Load(context.Context) (*State, error) {
	data, err := os.ReadFile(filepath.Clean(s.path))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read daemon state %s: %w", s.path, err)
	}

	checksumData, err := os.ReadFile(filepath.Clean(s.checksumPath()))
	if err != nil {
		return nil, fmt.Errorf("read daemon state checksum %s: %w", s.checksumPath(), err)
	}
	if got, want := strings.TrimSpace(string(checksumData)), checksum(data); got != want {
		return nil, fmt.Errorf("daemon state checksum mismatch for %s", s.path)
	}

	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("decode daemon state %s: %w", s.path, err)
	}
	if state.Isolation == "" {
		state.Isolation = config.DefaultIsolationMode
	}
	if err := config.ValidateIsolation(state.Isolation); err != nil {
		return nil, fmt.Errorf("invalid applied worker isolation: %w", err)
	}
	if state.Isolation == isolation.ModeNone {
		if state.ActiveMachine != goalstates.NSpawnMachineKube1 {
			return nil, fmt.Errorf("applied none worker has invalid slot %q", state.ActiveMachine)
		}
		if state.NodeConfig == nil || state.NodeConfig.Isolation != string(isolation.ModeNone) {
			return nil, fmt.Errorf("applied none worker has no matching runtime configuration")
		}
	}
	if state.Isolation == isolation.ModeContainer {
		if !validActiveMachine(state.ActiveMachine) || state.NodeConfig == nil || state.NodeConfig.Isolation != string(isolation.ModeContainer) {
			return nil, fmt.Errorf("applied OCI worker has invalid slot or runtime configuration")
		}
	}
	// Reapply may run while the daemon saves a new worker state. Store the
	// one-time SKU transition separately rather than overwrite that state.
	receipt, err := os.ReadFile(filepath.Clean(s.skuVersionPath()))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read SKU settings version: %w", err)
	}
	if err == nil {
		var change aksmachine.SKUVersionChange
		if err := json.Unmarshal(receipt, &change); err != nil {
			return nil, fmt.Errorf("decode SKU settings version: %w", err)
		}
		if change.Before == "" || change.After == "" {
			return nil, fmt.Errorf("incomplete SKU settings version")
		}
		if state.AppliedSettingsVersion == change.Before {
			state.AppliedSettingsVersion = change.After
		}
	}
	return &state, nil
}

func (s *fileStateStore) skuVersionPath() string { return s.path + ".sku-version" }

// WithMachineLock is shared by start reapply and the running daemon. The
// lock file stays in place: unlinking a held flock would allow a second owner.
func (s *fileStateStore) WithMachineLock(ctx context.Context, action func() error) (err error) {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o750); err != nil {
		return fmt.Errorf("create machine lock directory: %w", err)
	}
	file, err := os.OpenFile(filepath.Clean(s.path+".lock"), os.O_CREATE|os.O_RDWR, stateFileMode)
	if err != nil {
		return fmt.Errorf("open machine lock: %w", err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	err = wait.PollUntilContextCancel(ctx, 100*time.Millisecond, true, func(context.Context) (bool, error) {
		err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EINTR) {
			return false, nil
		}
		return err == nil, err
	})
	if err != nil {
		return fmt.Errorf("acquire machine lock: %w", err)
	}
	return action()
}

func (s *fileStateStore) RecordSKUVersion(change aksmachine.SKUVersionChange) error {
	data, err := json.Marshal(change)
	if err != nil {
		return err
	}
	return utilio.InstallFile(s.skuVersionPath(), bytes.NewReader(data), stateFileMode)
}

func (s *fileStateStore) Save(_ context.Context, state *State) error {
	if state == nil {
		return fmt.Errorf("daemon state is nil")
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal daemon state: %w", err)
	}
	data = append(data, '\n')
	if err := utilio.InstallFile(s.path, bytes.NewReader(data), stateFileMode); err != nil {
		return fmt.Errorf("write daemon state %s: %w", s.path, err)
	}
	if err := utilio.InstallFile(s.checksumPath(), strings.NewReader(checksum(data)+"\n"), stateFileMode); err != nil {
		return fmt.Errorf("write daemon state checksum %s: %w", s.checksumPath(), err)
	}
	return nil
}

func (s *fileStateStore) Delete(context.Context) error {
	if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove daemon state %s: %w", s.path, err)
	}
	if err := os.Remove(s.checksumPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove daemon state checksum %s: %w", s.checksumPath(), err)
	}
	if err := os.Remove(s.skuVersionPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove SKU settings version: %w", err)
	}
	return nil
}

func (s *fileStateStore) checksumPath() string {
	return s.path + ".sha256"
}

func checksum(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func nextAppliedState(current *State, goal aksmachine.GoalState, active *activeMachine) *State {
	next := &State{
		AppliedSettingsVersion:    goal.SettingsVersion,
		AppliedKubernetesVersion:  goal.KubernetesVersion,
		PreviousSettingsVersion:   "",
		PreviousKubernetesVersion: "",
	}
	if current != nil {
		next.PreviousSettingsVersion = current.AppliedSettingsVersion
		next.PreviousKubernetesVersion = current.AppliedKubernetesVersion
	}
	if active != nil {
		next.ActiveMachine = active.Name
	}
	return next
}

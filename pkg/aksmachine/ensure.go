package aksmachine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/Azure/AKSFlexNode/pkg/config"
	"github.com/Azure/unbounded/pkg/agent/phases"
)

type ensureMachineTask struct {
	machines     MachineClient
	goal         *GoalState
	logger       *slog.Logger
	require      bool
	metadataOnly bool
	versions     SKUVersionStore
}

// EnsureMachine returns a task that ensures this machine is registered in AKS.
// Local configuration remains authoritative during bootstrap. When the remote
// Kubernetes version already matches, the task adopts only the remote ETag as
// the reconciliation baseline; other remote settings do not replace the local
// goal. Subsequent ETag changes are handled by the daemon as new remote goals.
func EnsureMachine(machines MachineClient, goal *GoalState, require bool, logger *slog.Logger) phases.Task {
	return &ensureMachineTask{machines: machines, goal: goal, require: require, logger: logger}
}

// EnsureMachineSKU ensures an existing Machine has the configured host SKU.
// It records a confirmed metadata-only write without claiming other settings were applied.
func EnsureMachineSKU(machines MachineClient, cfg *config.Config, logger *slog.Logger, versions SKUVersionStore) phases.Task {
	return &ensureMachineTask{
		machines:     machines,
		goal:         &GoalState{SKUName: cfg.Node.SKUName},
		logger:       logger,
		require:      cfg.Agent.RequireMachineRegistration != nil && *cfg.Agent.RequireMachineRegistration,
		metadataOnly: true,
		versions:     versions,
	}
}

func (t *ensureMachineTask) Name() string { return "ensure-machine" }

func (t *ensureMachineTask) Do(ctx context.Context) error {
	if t.metadataOnly && t.goal.SKUName == "" {
		return nil
	}
	if t.metadataOnly && t.versions != nil {
		return t.versions.WithMachineLock(ctx, func() error { return t.ensure(ctx) })
	}
	return t.ensure(ctx)
}

func (t *ensureMachineTask) ensure(ctx context.Context) error {
	remoteMachine, err := t.fetchRemoteMachine(ctx)
	if err != nil {
		return t.handleError("get machine", err)
	}

	if remoteMachine != nil && remoteMachine.Goal.SKUName != "" {
		if err := validateRequestedSKU(remoteMachine.Goal.SKUName, t.goal.SKUName); err != nil {
			return t.handleError("update machine", err)
		}
	}

	operation := "update machine"
	var previousVersion string
	switch {
	case remoteMachine == nil && t.metadataOnly:
		t.logger.Info("machine not found, skipping SKU registration")
		return nil
	case remoteMachine == nil:
		operation = "create machine"
		desired := *t.goal
		desired.SettingsVersion = ""
		remoteMachine, err = t.machines.Create(ctx, desired)
	case !t.metadataOnly && remoteMachine.Goal.KubernetesVersion != t.goal.KubernetesVersion:
		t.logger.Info("updating registered machine from local bootstrap config",
			"remoteKubernetesVersion", remoteMachine.Goal.KubernetesVersion, "localKubernetesVersion", t.goal.KubernetesVersion)
		desired := *t.goal
		desired.SettingsVersion = remoteMachine.Goal.SettingsVersion
		remoteMachine, err = t.machines.Create(ctx, desired)
	case t.goal.SKUName != "" && remoteMachine.Goal.SKUName == "":
		previousVersion = remoteMachine.Goal.SettingsVersion
		t.logger.Info("ensuring machine vmSize", "skuName", t.goal.SKUName)
		remoteMachine, err = t.machines.EnsureSKU(ctx, t.goal.SKUName, remoteMachine.Goal.SettingsVersion)
	default:
		t.logger.Info("machine already registered, skipping")
	}
	if err != nil {
		return t.handleError(operation, err)
	}
	if err := validateMachineForGoal(remoteMachine, *t.goal); err != nil {
		return t.handleError(operation, err)
	}
	if !t.metadataOnly {
		t.goal.SettingsVersion = remoteMachine.Goal.SettingsVersion
	} else if t.versions != nil && previousVersion != "" && remoteMachine.skuWriteVersion != "" && remoteMachine.skuWriteVersion != previousVersion {
		if err := t.versions.RecordSKUVersion(SKUVersionChange{Before: previousVersion, After: remoteMachine.skuWriteVersion}); err != nil {
			return fmt.Errorf("record SKU settings version: %w", err)
		}
	}
	return nil
}

func (t *ensureMachineTask) fetchRemoteMachine(ctx context.Context) (*Machine, error) {
	machine, err := t.machines.Get(ctx)
	var notFound *NotFoundError
	if errors.As(err, &notFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := machine.Validate(); err != nil {
		return nil, fmt.Errorf("AKS returned an invalid machine: %w", err)
	}
	return machine, nil
}

func validateRequestedSKU(actual, requested string) error {
	if requested != "" && actual != requested {
		return fmt.Errorf("AKS machine vmSize %q does not match local requested skuName %q", actual, requested)
	}
	return nil
}

func validateMachineForGoal(machine *Machine, goal GoalState) error {
	if err := machine.Validate(); err != nil {
		return fmt.Errorf("AKS returned an invalid machine: %w", err)
	}
	if goal.KubernetesVersion != "" && machine.Goal.KubernetesVersion != goal.KubernetesVersion {
		return fmt.Errorf(
			"AKS machine Kubernetes version %q does not match local bootstrap version %q",
			machine.Goal.KubernetesVersion,
			goal.KubernetesVersion,
		)
	}
	return validateRequestedSKU(machine.Goal.SKUName, goal.SKUName)
}

func (t *ensureMachineTask) handleError(operation string, err error) error {
	if t.require {
		return fmt.Errorf("ensure-machine: %s: %w", operation, err)
	}
	t.logger.Warn("skipping AKS machine registration after failure", "operation", operation, "error", err)
	return nil
}

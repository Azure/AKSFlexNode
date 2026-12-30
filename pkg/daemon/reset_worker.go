package daemon

import (
	"context"
	"log/slog"
	"time"

	"github.com/Azure/AKSFlexNode/pkg/internal/agentruntime"
	"github.com/Azure/AKSFlexNode/pkg/yurthub"
	"github.com/Azure/unbounded/pkg/agent/goalstates"
	"github.com/Azure/unbounded/pkg/agent/hostnode"
	"github.com/Azure/unbounded/pkg/agent/phases"
)

func hubWorker(scope string, worker agentruntime.WorkerContext) yurthub.Worker {
	return yurthub.Worker{
		Scope:       scope,
		Root:        worker.Root,
		Exec:        worker.Exec,
		KubeletUnit: worker.KubeletUnit,
		Mode:        worker.Mode,
	}
}

// ResetWorker discovers ownership at execution time, after CLI daemon shutdown.
func ResetWorker(log *slog.Logger, worker agentruntime.Runtime, hostHub phases.Task) phases.Task {
	return hostnode.Func("reset-worker", func(ctx context.Context) error {
		// Detach Trident before destroying the worker PKI. A broken optional
		// unit must not prevent decommissioning the worker.
		if goalstates.HostIsAzureContainerLinux() {
			removeACLConfig(ctx, log, aclConfig(false).Remove)
		}
		plan := worker.PlanReset(log)

		tasks := []phases.Task{plan.Stop()}
		if plan.HasHostNativeState() {
			tasks = append(tasks, hostHub)
		}
		tasks = append(tasks, plan.Finish())

		return phases.Serial(log, tasks...).Do(ctx)
	})
}

func removeACLConfig(ctx context.Context, log *slog.Logger, remove func(context.Context, *slog.Logger) error) {
	cleanup, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := remove(cleanup, log); err != nil {
		log.Warn("Failed to remove Flex Trident configuration; continuing worker reset", "error", err)
	}
}
